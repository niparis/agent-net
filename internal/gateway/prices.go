package gateway

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// Prices builds the read-only prices view of agent_machines_find: the readings
// that say what a start or a merge costs now. It reads the usage reports, the
// quota readings, the step tasks and the revisions, and writes nothing.
// project narrows the queue and the files, machine narrows the machines; both
// are optional.
func (g *Gateway) Prices(project, machine string) (*protocol.PricesView, error) {
	now := g.store.now()
	view := &protocol.PricesView{GeneratedAt: now.Unix()}
	var err error
	if view.Machines, err = g.machinePrices(machine, now); err != nil {
		return nil, err
	}
	if view.Providers, err = g.providerPrices(); err != nil {
		return nil, err
	}
	if view.MergeQueue, err = g.mergeQueuePrices(project, now); err != nil {
		return nil, err
	}
	if view.ActiveFiles, view.ActiveFilesTotal, err = g.activeFilePrices(project); err != nil {
		return nil, err
	}
	return view, nil
}

func (g *Gateway) machinePrices(machine string, now time.Time) ([]protocol.MachinePrice, error) {
	nodes, err := g.nodesWithState()
	if err != nil {
		return nil, err
	}
	snap, err := g.store.SettingsSnapshot()
	if err != nil {
		return nil, err
	}
	reports := g.usage.all()
	out := []protocol.MachinePrice{}
	for _, n := range nodes {
		if machine != "" && !equalFoldAny(n.Hostname, machine) && !equalFoldAny(n.NodeID, machine) {
			continue
		}
		cap := machineCapabilityOf(snap, n.NodeID)
		row := protocol.MachinePrice{ID: n.NodeID, Name: n.Hostname, Online: n.Online, Tags: cap.Tags, Reserved: cap.Reserved, Headroom: -1}
		if row.Tags == nil {
			row.Tags = []string{}
		}
		if e, ok := reports[n.NodeID]; ok {
			row.Live = now.Sub(e.at) <= protocol.UsageStaleSeconds*time.Second
			if w := e.rep.Workers; w != nil {
				row.Running, row.Room, row.Headroom, row.Reason = w.Running, w.Room, w.Headroom, w.Reason
			}
			if s := e.rep.TestSlot; s != nil {
				row.SlotHeld, row.SlotClass, row.SlotQueued, row.SlotDraining = s.Held, s.Class, len(s.Queued), s.Draining
			}
		}
		out = append(out, row)
	}
	if machine != "" && len(out) == 0 {
		return nil, fmt.Errorf("unknown machine %q; use agent_machines_find to find its name", machine)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !strings.EqualFold(out[i].Name, out[j].Name) {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// providerPrices reads the owner's quota (the one reading a start decides on)
// and the burn of the workers running now.
func (g *Gateway) providerPrices() ([]protocol.ProviderPrice, error) {
	agents, err := g.store.Agents(protocol.QueryAgents{OnlineOnly: true})
	if err != nil {
		return nil, err
	}
	q := g.withQuotaBurn(g.ownerQuotas(""), agents)
	out := []protocol.ProviderPrice{}
	if q == nil {
		return out, nil
	}
	running := map[string]int{}
	for _, a := range agents {
		if a.Worker != nil {
			running[protocol.QuotaProviderForStart(a.Harness, a.Model)]++
		}
	}
	for _, p := range q.Providers {
		price := protocol.ProviderPrice{Provider: p.Provider, Plan: p.Plan, Stale: p.Stale, Error: p.Error, Running: running[p.Provider], Windows: []protocol.ProviderWindowPrice{}}
		price.BurnHold, _ = model.ProviderBurnHold(q, p.Provider)
		for _, w := range p.Windows {
			price.Windows = append(price.Windows, protocol.ProviderWindowPrice{ID: w.ID, Label: w.Label, PercentUsed: w.PercentUsed,
				Headroom: math.Max(0, 100-w.PercentUsed), ResetsAt: w.ResetsAt, Pace: w.Pace, Exhausted: protocol.QuotaWindowUsedUp(w)})
		}
		out = append(out, price)
	}
	return out, nil
}

// mergeQueuePrices measures the steps that the merger owns on open changes.
// The store keeps no claim time, so a wait is the time since the step became
// ready, for the steps nobody has claimed yet.
func (g *Gateway) mergeQueuePrices(project string, now time.Time) ([]protocol.MergeQueuePrice, error) {
	rows, err := g.store.db.Query(`SELECT c.project, t.claimed_by<>'', t.created_at
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id
		WHERE t.owner_node='/merger' AND c.state='open' AND (?1='' OR c.project=?1)`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	waits := map[string][]int64{}
	claimed := map[string]int{}
	for rows.Next() {
		var proj string
		var isClaimed bool
		var created int64
		if err := rows.Scan(&proj, &isClaimed, &created); err != nil {
			return nil, err
		}
		if isClaimed {
			claimed[proj]++
			if _, ok := waits[proj]; !ok {
				waits[proj] = nil
			}
			continue
		}
		waits[proj] = append(waits[proj], max(0, now.Unix()-created))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, ok := waits[project]; project != "" && !ok {
		waits[project] = nil
	}
	out := []protocol.MergeQueuePrice{}
	for proj, w := range waits {
		sort.Slice(w, func(i, j int) bool { return w[i] < w[j] })
		q := protocol.MergeQueuePrice{Project: proj, Depth: len(w), Claimed: claimed[proj]}
		if len(w) > 0 {
			q.OldestWaitS, q.P50WaitS, q.P90WaitS = w[len(w)-1], percentile(w, 0.5), percentile(w, 0.9)
		}
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out, nil
}

// percentile is the nearest-rank percentile of sorted values.
func percentile(sorted []int64, p float64) int64 {
	return sorted[int(math.Ceil(p*float64(len(sorted))))-1]
}

// activeFilePrices lists the files that the newest revision of each open
// change touches, read from the revision's diff stat.
func (g *Gateway) activeFilePrices(project string) ([]protocol.ActiveFilesPrice, int, error) {
	rows, err := g.store.db.Query(`SELECT c.project, c.id, r.diff_stat
		FROM delivery_changes c JOIN delivery_revisions r ON r.change_id=c.id AND r.number=c.revision
		WHERE c.state='open' AND (?1='' OR c.project=?1) ORDER BY c.project, c.seq`, project)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	byFile := map[[2]string]*protocol.ActiveFilesPrice{}
	for rows.Next() {
		var proj, id, stat string
		if err := rows.Scan(&proj, &id, &stat); err != nil {
			return nil, 0, err
		}
		for _, path := range diffStatPaths(stat) {
			key := [2]string{proj, path}
			if byFile[key] == nil {
				byFile[key] = &protocol.ActiveFilesPrice{Project: proj, Path: path, Changes: []string{}}
			}
			byFile[key].Changes = append(byFile[key].Changes, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	out := make([]protocol.ActiveFilesPrice, 0, len(byFile))
	for _, f := range byFile {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Changes) != len(out[j].Changes) {
			return len(out[i].Changes) > len(out[j].Changes)
		}
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		return out[i].Path < out[j].Path
	})
	total := len(out)
	if total > protocol.MaxPricesFiles {
		out = out[:protocol.MaxPricesFiles]
	}
	return out, total, nil
}

var renameBraces = regexp.MustCompile(`\{[^{}]*? => ([^{}]*)\}`)

// diffStatPaths reads the file paths from a git diff --stat: the text before
// " | " on each line. A rename counts as its new path. The summary line has no
// " | " and a stat cut at the size limit may hold an ellipsis line, so both are
// skipped.
func diffStatPaths(stat string) []string {
	var paths []string
	for _, line := range strings.Split(stat, "\n") {
		path, _, ok := strings.Cut(line, " | ")
		path = strings.TrimSpace(path)
		if !ok || path == "" || strings.HasPrefix(path, "...") {
			continue
		}
		path = renameBraces.ReplaceAllString(path, "$1")
		if _, after, found := strings.Cut(path, " => "); found {
			path = after
		}
		paths = append(paths, strings.ReplaceAll(path, "//", "/"))
	}
	return paths
}
