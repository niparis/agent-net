package workers

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"unicode"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// QualityPreviewInputs holds what every node's preview reads from the store.
// NodesInfo reads it once per call instead of once per node.
type QualityPreviewInputs struct {
	Profiles  []protocol.WorkerProfile
	Providers protocol.WorkerProviders
	Protected protocol.ProtectedProviders
	Scores    []protocol.ModelScore
	Minimums  map[string]float64
	Floors    protocol.WorkerFloors
	// Agents is the online roster the burn of the start is read from.
	Agents []protocol.AgentView
	// Running counts the online workers by quota provider, per node.
	Running map[string]map[string]int
}

// QualityPreviewInputs reads the store values a preview needs.
func (c *Coordinator) QualityPreviewInputs() (QualityPreviewInputs, error) {
	in := QualityPreviewInputs{}
	var err error
	if in.Profiles, err = c.store.WorkerProfiles(); err != nil {
		return in, err
	}
	if in.Providers, err = c.store.WorkerProviders(); err != nil {
		return in, err
	}
	if in.Protected, err = c.store.ProtectedProviders(); err != nil {
		return in, err
	}
	if in.Scores, err = c.store.Scores(); err != nil {
		return in, err
	}
	if in.Minimums, err = c.store.DifficultyMinimums(); err != nil {
		return in, err
	}
	if in.Running, err = c.store.OnlineWorkerCounts(); err != nil {
		return in, err
	}
	if in.Floors, err = c.store.WorkerFloors(); err != nil {
		return in, err
	}
	if in.Agents, err = c.store.OnlineWorkerAgents(); err != nil {
		return in, err
	}
	return in, nil
}

// QualityPreview previews the pick for every difficulty level. The reads that
// do not depend on the level are made once: the quality settings and the
// rotation for the node.
//
// The picks are a function of the roster, the scores, the minimums, the
// quotas, the running counts, the protected providers and the rotation. Their
// values are hashed, and a node whose hash is unchanged since the last call
// gets the picks of that call. A changed profile, score, quota, rotation or
// track record changes the hash on the next call, so a stored answer is never
// older than its inputs.
//
// buildCandidates is the gateway's candidate build; it keeps the gateway's
// cached reads for this call.
func (c *Coordinator) QualityPreview(in QualityPreviewInputs, node protocol.NodeView, buildCandidates func(node *protocol.NodeView, profiles []protocol.WorkerProfile, providers protocol.WorkerProviders, quotas *protocol.Quotas) ([]protocol.WorkerModelCandidate, error)) (map[string]string, map[string]string, map[string]string, error) {
	if !node.Online || node.Launch == nil || !*node.Launch {
		return nil, nil, nil, nil
	}
	running := in.Running[node.NodeID]
	if running == nil {
		running = map[string]int{}
	}
	// The start reads the owner's subscriptions once, with the burn of the
	// workers that run now, so the preview decides on the same reading.
	quotas := c.WithQuotaBurn(c.ownerQuotas(node.NodeID), in.Agents)
	candidates, err := buildCandidates(&node, in.Profiles, in.Providers, quotas)
	if err != nil {
		return nil, nil, nil, err
	}
	rotation, rotationErr := c.store.WorkerRotation()
	snapshot, err := c.chooseFacts(&node, candidates, quotas, in.Floors, nil)
	if err != nil {
		return nil, nil, nil, err
	}

	// The cell table is read once per call. A level previews at the middle of its
	// D range. The table revision is part of the key below.
	table := c.pickerTable()
	key, keyed := PreviewKey(node.NodeID, in, quotas, running, candidates, table.Revision, rotation, rotationErr)
	if keyed {
		if out, reasons, models, ok := c.previewMemoGet(node.NodeID, key); ok {
			return out, reasons, models, nil
		}
	}

	out := map[string]string{}
	reasons := map[string]string{}
	models := map[string]string{}
	for _, level := range protocol.DifficultyLevels {
		chosen, err := c.Choose(ChooseRequest{
			Purpose:    model.PurposePreview,
			Node:       &node,
			Candidates: candidates,
			Difficulty: level,
			D:          protocol.PickerD(nil, level),
			Scores:     in.Scores,
			Minimums:   in.Minimums,
			Quotas:     quotas,
			Running:    running,
			Protected:  in.Protected,
			Floors:     in.Floors,
			Facts:      &snapshot,
			Rotation:   &rotation,
		})
		if err == nil {
			out[level] = QualityModelFamily(chosen.Choice.Model)
			models[level] = QualityModelKey(chosen.Choice.Model)
			if reason := QualityPaceClause(chosen.Choice.QuotaNote); reason != "" {
				reasons[level] = reason
			}
		}
	}
	if keyed {
		c.previewMemoPut(node.NodeID, key, out, reasons, models)
	}
	return out, reasons, models, nil
}

// PreviewKey hashes everything the picks of one node are computed from. It
// reports false when an input cannot be hashed, and the caller then computes
// without the stored answer.
func PreviewKey(node string, in QualityPreviewInputs, quotas *protocol.Quotas, running map[string]int, candidates []protocol.WorkerModelCandidate, pickerRevision uint64, rotation protocol.WorkerRotation, rotationErr error) ([32]byte, bool) {
	if rotationErr != nil {
		return [32]byte{}, false
	}
	raw, err := json.Marshal(struct {
		Node       string
		Candidates []protocol.WorkerModelCandidate
		Picker     uint64
		Scores     []protocol.ModelScore
		Minimums   map[string]float64
		Floors     protocol.WorkerFloors
		Quotas     *protocol.Quotas
		Running    map[string]int
		Protected  protocol.ProtectedProviders
		Rotation   protocol.WorkerRotation
	}{node, candidates, pickerRevision, in.Scores, in.Minimums, in.Floors, quotas, running, in.Protected, rotation})
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(raw), true
}

// PreviewMemo keeps the last picks of each node with the hash of their inputs.
type PreviewMemo struct {
	mu sync.Mutex
	m  map[string]previewEntry
	// hits counts the answers served from the stored picks.
	hits int
}

type previewEntry struct {
	key                    [32]byte
	picks, reasons, models map[string]string
}

func copyStrings(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Get returns the stored picks of one node for key.
func (p *PreviewMemo) Get(node string, key [32]byte) (picks, reasons, models map[string]string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, found := p.m[node]
	if !found || e.key != key {
		return nil, nil, nil, false
	}
	p.hits++
	return copyStrings(e.picks), copyStrings(e.reasons), copyStrings(e.models), true
}

// Put stores the picks of one node with the hash of their inputs.
func (p *PreviewMemo) Put(node string, key [32]byte, picks, reasons, models map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]previewEntry{}
	}
	p.m[node] = previewEntry{key, copyStrings(picks), copyStrings(reasons), copyStrings(models)}
}

// reset drops every stored answer.
func (p *PreviewMemo) reset() {
	p.mu.Lock()
	p.m = nil
	p.mu.Unlock()
}

func (c *Coordinator) previewMemoGet(node string, key [32]byte) (picks, reasons, models map[string]string, ok bool) {
	if c.deps.PreviewMemoGet != nil {
		return c.deps.PreviewMemoGet(node, key)
	}
	return c.memo.Get(node, key)
}

func (c *Coordinator) previewMemoPut(node string, key [32]byte, picks, reasons, models map[string]string) {
	if c.deps.PreviewMemoPut != nil {
		c.deps.PreviewMemoPut(node, key, picks, reasons, models)
		return
	}
	c.memo.Put(node, key, picks, reasons, models)
}

// QualityPaceClause preserves the chooser's concise pace description.
func QualityPaceClause(note string) string {
	clause, _, _ := strings.Cut(note, " (")
	if strings.Contains(clause, " ahead of pace") || strings.Contains(clause, " behind pace") {
		return clause
	}
	return ""
}

// OnlineWorkerAgents reads only the worker facts the burn projection needs.
// It is the light read for a preview, which runs on every NodesInfo call.
func (s *Store) OnlineWorkerAgents() ([]protocol.AgentView, error) {
	rows, err := s.db.Query(`SELECT id, node_id, harness, model, worker FROM sessions
		WHERE archived_at=0 AND online=1 AND worker<>'' AND harness NOT IN ('bot','owner')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.AgentView
	for rows.Next() {
		var a protocol.AgentView
		var worker string
		if err := rows.Scan(&a.SessionID, &a.NodeID, &a.Harness, &a.Model, &worker); err != nil {
			return nil, err
		}
		var w protocol.WorkerInfo
		if json.Unmarshal([]byte(worker), &w) != nil {
			continue
		}
		a.Worker = &w
		out = append(out, a)
	}
	return out, rows.Err()
}

// OnlineWorkerCounts counts the online workers by node and quota provider. It
// reads the same sessions as Agents(OnlineOnly) with a worker, without the
// delegation and charter work a full agent view needs.
func (s *Store) OnlineWorkerCounts() (map[string]map[string]int, error) {
	rows, err := s.db.Query(`SELECT s.node_id, s.harness, s.model, s.worker
		FROM sessions s LEFT JOIN nodes n ON n.id = s.node_id
		WHERE s.archived_at=0 AND n.id IS NOT NULL AND s.online=1 AND s.worker<>'' AND s.harness NOT IN ('bot','owner')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]int{}
	for rows.Next() {
		var node, harness, model, worker string
		if err := rows.Scan(&node, &harness, &model, &worker); err != nil {
			return nil, err
		}
		var w protocol.WorkerInfo
		if json.Unmarshal([]byte(worker), &w) != nil {
			continue
		}
		if out[node] == nil {
			out[node] = map[string]int{}
		}
		out[node][protocol.QuotaProviderForStart(harness, model)]++
	}
	return out, rows.Err()
}

// QualityModel folds a model name into its lower case base name without the
// effort suffix.
func QualityModel(model string) string {
	model, _ = protocol.SplitModelLevel(model)
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	return strings.ToLower(model)
}

// QualityModelFamily folds a model name into the family the owner reads:
// deepseek, luna, sol, terra, sonnet or opus. An unknown name is its own row.
func QualityModelFamily(model string) string {
	name := QualityModel(model)
	if name == "" {
		return "default"
	}
	for _, token := range strings.FieldsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		switch token {
		case "deepseek", "luna", "sol", "terra", "sonnet", "opus":
			return token
		}
	}
	return name
}

// QualityModelKey is a model's row name in the preview: its family and, when
// the model names one, its effort ("gpt-6.1-terra:high" is "terra high").
func QualityModelKey(model string) string {
	family := QualityModelFamily(model)
	if i := strings.LastIndex(model, ":"); i >= 0 && i < len(model)-1 {
		return family + " " + model[i+1:]
	}
	return family
}
