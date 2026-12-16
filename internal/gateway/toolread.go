package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// The read tools of the tool redesign. Filtering and paging happen here, in
// the process that holds the data; the local daemon only forwards the request
// with the verified caller.

const (
	readDefaultLimit = 25
	readMaxLimit     = 100
)

// readCursor is the opaque page marker. It is bound to the caller and to a
// hash of the filters and sort order, so it cannot be reused with another
// query.
type readCursor struct {
	V      int    `json:"v"`
	Caller string `json:"c"`
	Query  string `json:"q"`
	Offset int    `json:"o"`
}

func encodeReadCursor(c readCursor) string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeReadCursor(s string) (readCursor, error) {
	var c readCursor
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.V != 1 || c.Offset < 0 {
		return c, fmt.Errorf("that cursor is not valid; start again without cursor")
	}
	return c, nil
}

// readQueryHash is the fingerprint of the filters and sort order.
func readQueryHash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// readPaging is one list request after validation.
type readPaging struct {
	Caller string
	Query  string
	Limit  int
	Offset int
}

func newReadPaging(caller, cursor, query string, limit int) (readPaging, error) {
	limit = normalizeLimit(limit)
	// The limit is part of the fingerprint too: an offset cursor with another
	// page size would leave a gap or repeat rows.
	query += "|limit=" + strconv.Itoa(limit)
	p := readPaging{Caller: caller, Query: query, Limit: limit}
	if cursor == "" {
		return p, nil
	}
	c, err := decodeReadCursor(cursor)
	if err != nil {
		return p, err
	}
	if c.Caller != caller || c.Query != query {
		return p, fmt.Errorf("that cursor belongs to another query; start again without cursor")
	}
	p.Offset = c.Offset
	return p, nil
}

// page returns the slice bounds and the next cursor, if any.
func (p readPaging) page(total int) (start, end int, next string) {
	start = p.Offset
	if start > total {
		start = total
	}
	end = start + p.Limit
	if end > total {
		end = total
	}
	if end < total {
		next = encodeReadCursor(readCursor{V: 1, Caller: p.Caller, Query: p.Query, Offset: end})
	}
	return start, end, next
}

func normalizeLimit(n int) int {
	if n <= 0 {
		return readDefaultLimit
	}
	if n > readMaxLimit {
		return readMaxLimit
	}
	return n
}

func pageNote(shown, total int, next string) string {
	if next == "" {
		return ""
	}
	return fmt.Sprintf("Showing %d of %d. Pass next_cursor for the next page, or narrow the filters.", shown, total)
}

func checkDetail(detail string) (string, error) {
	switch detail {
	case "":
		return "concise", nil
	case "concise", "full":
		return detail, nil
	}
	return "", fmt.Errorf("detail must be concise or full. Example: {\"detail\":\"full\"}")
}

func checkOnline(online, def string) (string, error) {
	switch online {
	case "":
		return def, nil
	case "online", "offline", "any":
		return online, nil
	}
	return "", fmt.Errorf("online must be online, offline or any. Example: {\"online\":\"any\"}")
}

func checkKinds(kinds []string) (map[string]bool, error) {
	if len(kinds) == 0 {
		kinds = []string{"agent", "worker", "merger", "cto"}
	}
	out := map[string]bool{}
	for _, kind := range kinds {
		switch kind {
		case "agent", "worker", "owner", "bot", "merger", "cto":
			out[kind] = true
		default:
			return nil, fmt.Errorf("kind must be agent, worker, merger, cto, owner or bot. Example: {\"kind\":[\"agent\"]}")
		}
	}
	return out, nil
}

func equalFoldAny(s string, values ...string) bool {
	for _, v := range values {
		if v != "" && strings.EqualFold(s, v) {
			return true
		}
	}
	return false
}

func rfc3339(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

func agoText(unix int64, now time.Time) string {
	if unix <= 0 {
		return ""
	}
	d := now.Sub(time.Unix(unix, 0))
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm ago", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh ago", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func durationText(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func sessionKind(a protocol.AgentView) string {
	return protocol.SessionType(a.Harness, a.Worker, a.Type)
}

func sessionRow(a protocol.AgentView, full bool, now time.Time, name func(string) string) protocol.SessionRow {
	row := protocol.SessionRow{
		AgentID: a.AgentID, AgentName: a.AgentName, RepoLead: a.RepoLead,
		RepoAgentCount:     a.RepoAgentCount,
		ID:                 a.SessionID,
		Name:               a.Profile.Name,
		Kind:               sessionKind(a),
		Type:               sessionKind(a),
		Machine:            a.Hostname,
		Project:            projectOfSession(a),
		ProjectDisplayName: a.ProjectDisplayName,
		Harness:            a.Harness,
		Model:              a.Model,
		Mode:               a.Mode,
		ModelDrift:         protocol.ModelDrift(a.RequestedModel, a.Model),
		Online:             a.Online,
		Status:             a.Status,
		Task:               a.Profile.Task,
		LastSeen:           rfc3339(a.LastSeen),
		Parent:             a.Parent,
		NoParent:           a.NoParent,
	}
	if a.Harness == "cto" && a.Online {
		row.Availability = "wakes on message"
	}
	if a.ToolsDisconnected() {
		row.Tools = protocol.ToolsDisconnected
	}
	if a.Online {
		row.Warning = a.Warning
	}
	if a.TaskStarted > 0 {
		started := rfc3339(a.TaskStarted)
		row.TaskStarted = &started
	}
	if w := a.Waiting; w != nil && a.Online && a.Worker == nil && !protocol.IsOwner(a.Harness) {
		row.Status = protocol.StatusWaitingForUser
		row.Waiting = &protocol.WaitingRow{Kind: w.Kind, Since: rfc3339(w.Since)}
	}
	row.Status, row.BackgroundTask = protocol.ReadStatus(row.Status)
	if a.Online && a.Status == "busy" && a.BusySince > 0 {
		row.BusyFor = durationText(now.Sub(time.Unix(0, a.BusySince)))
	}
	if !full {
		return row
	}
	row.LastSeenAgo = agoText(a.LastSeen, now)
	row.Folder = a.Cwd
	row.Branch = a.Repo.Branch
	row.Remote = a.Repo.Remote
	row.Function = a.Profile.Function
	row.Expertise = a.Profile.Expertise
	row.Capabilities = a.Profile.Capabilities
	row.Purpose = a.Charter.Purpose
	row.Charter = &protocol.ReadCharter{
		Purpose:         a.Charter.Purpose,
		PurposeFallback: a.Charter.PurposeFallback,
	}
	if len(a.Charter.Rules) > 0 {
		row.Rules = map[string]string{}
		for _, rule := range a.Charter.Rules {
			row.Rules[rule.Name] = rule.Value
		}
	}
	row.Loop = a.Loop
	if a.Worker != nil {
		state := "ended"
		if a.Online {
			state = "running"
		}
		difficulty := a.Worker.DifficultyUsed
		if difficulty == "" {
			difficulty = a.Worker.DifficultyAsked
		}
		runTime := ""
		if a.Worker.StartedAt > 0 {
			runTime = durationText(now.Sub(time.Unix(a.Worker.StartedAt, 0)))
		}
		row.Worker = &protocol.SessionWorker{
			ID:         a.Worker.ID,
			State:      state,
			Model:      a.Model,
			Difficulty: difficulty,
			Caller:     protocol.SessionRefRow{ID: a.Worker.Owner, Name: name(a.Worker.Owner)},
			RunTime:    runTime,
		}
	}
	return row
}

// FindSessions answers agent_sessions_find.
func (s *Store) FindSessions(p protocol.SessionsFindRequest) (protocol.SessionsPage, error) {
	if p.Session != "" {
		res, err := s.GetSession(protocol.SessionGetRequest{Session: p.Session, Caller: p.Caller})
		if err != nil {
			return protocol.SessionsPage{}, err
		}
		return protocol.SessionsPage{
			Items: []protocol.SessionRow{res.Session},
			Total: 1,
		}, nil
	}
	kinds, err := checkKinds(p.Kind)
	if err != nil {
		return protocol.SessionsPage{}, err
	}
	var canonicalKinds []string
	for kind := range kinds {
		canonicalKinds = append(canonicalKinds, kind)
	}
	sort.Strings(canonicalKinds)
	detail, err := checkDetail(p.Detail)
	if err != nil {
		return protocol.SessionsPage{}, err
	}
	online, err := checkOnline(p.Online, "online")
	if err != nil {
		return protocol.SessionsPage{}, err
	}
	if p.MatchAny != nil && len(p.MatchAny) == 0 {
		return protocol.SessionsPage{}, fmt.Errorf("match_any needs at least one alternative. Example: {\"match_any\":[{\"harness\":\"opencode\"}]}")
	}
	for _, m := range p.MatchAny {
		if m.Harness == "" && m.Model == "" {
			return protocol.SessionsPage{}, fmt.Errorf("each match_any alternative needs harness or model. Example: {\"match_any\":[{\"model\":\"terra\"}]}")
		}
	}
	query := readQueryHash(struct {
		Machine, Project, Harness, Model, Online, Text, Detail string
		Kind                                                   []string
		MatchAny                                               []protocol.SessionMatch
		Sort                                                   string
	}{p.Machine, p.Project, p.Harness, p.Model, online, p.Text, detail, canonicalKinds, p.MatchAny, "last_seen_desc_id"})
	paging, err := newReadPaging(p.Caller, p.Cursor, query, p.Limit)
	if err != nil {
		return protocol.SessionsPage{}, err
	}

	agents, err := s.Agents(protocol.QueryAgents{IncludeOwners: true})
	if err != nil {
		return protocol.SessionsPage{}, err
	}
	names := map[string]string{}
	for _, a := range agents {
		names[a.SessionID] = a.Profile.Name
	}
	name := func(id string) string { return names[id] }
	text := strings.ToLower(p.Text)
	var matched []protocol.AgentView
	for _, a := range agents {
		if !kinds[sessionKind(a)] {
			continue
		}
		if online != "any" && a.Online != (online == "online") {
			continue
		}
		if p.Machine != "" && !equalFoldAny(a.Hostname, p.Machine) && !equalFoldAny(a.NodeID, p.Machine) {
			continue
		}
		if p.Project != "" && !equalFoldAny(projectOfSession(a), p.Project) {
			continue
		}
		if p.Harness != "" && !strings.EqualFold(a.Harness, p.Harness) {
			continue
		}
		if p.Model != "" && !strings.Contains(strings.ToLower(a.Model), strings.ToLower(p.Model)) {
			continue
		}
		if text != "" {
			hay := strings.ToLower(strings.Join(append([]string{a.SessionID, a.Profile.Name, a.Profile.Function,
				projectOfSession(a), a.Profile.Task, a.Profile.Expertise, a.Cwd, a.Hostname,
				a.Repo.Branch, a.Repo.Remote}, a.Profile.Capabilities...), " "))
			if !strings.Contains(hay, text) {
				continue
			}
		}
		if len(p.MatchAny) > 0 && !matchesAny(a, p.MatchAny) {
			continue
		}
		matched = append(matched, a)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].LastSeen != matched[j].LastSeen {
			return matched[i].LastSeen > matched[j].LastSeen
		}
		return matched[i].SessionID < matched[j].SessionID
	})

	total := len(matched)
	start, end, next := paging.page(total)
	page := protocol.SessionsPage{Items: []protocol.SessionRow{}, Total: total, NextCursor: next}
	now := s.now()
	for _, a := range matched[start:end] {
		page.Items = append(page.Items, sessionRow(a, detail == "full", now, name))
	}
	page.Note = pageNote(len(page.Items), total, next)
	return page, nil
}

func matchesAny(a protocol.AgentView, alts []protocol.SessionMatch) bool {
	for _, alt := range alts {
		if alt.Harness != "" && !strings.EqualFold(a.Harness, alt.Harness) {
			continue
		}
		if alt.Model != "" && !strings.Contains(strings.ToLower(a.Model), strings.ToLower(alt.Model)) {
			continue
		}
		return true
	}
	return false
}

// GetSession answers agent_sessions_find when session names one ID or exact name.
func (s *Store) GetSession(p protocol.SessionGetRequest) (protocol.SessionGetResult, error) {
	id := strings.TrimSpace(p.Session)
	if id == "" {
		return protocol.SessionGetResult{}, fmt.Errorf("session is required. Example: {\"session\":\"s01\"}")
	}
	a, ok, err := s.Agent(id)
	if err != nil {
		return protocol.SessionGetResult{}, err
	}
	if !ok {
		agents, err := s.Agents(protocol.QueryAgents{IncludeOwners: true})
		if err != nil {
			return protocol.SessionGetResult{}, err
		}
		var matches []protocol.AgentView
		for _, candidate := range agents {
			if strings.EqualFold(candidate.Profile.Name, id) {
				matches = append(matches, candidate)
			}
		}
		if len(matches) > 1 {
			return protocol.SessionGetResult{}, fmt.Errorf("more than one session is named %q; use its session ID", p.Session)
		}
		if len(matches) == 1 {
			a, ok = matches[0], true
		}
	}
	if !ok {
		return protocol.SessionGetResult{}, fmt.Errorf("unknown session %q; use agent_sessions_find to find its ID or name", p.Session)
	}
	names := map[string]string{a.SessionID: a.Profile.Name}
	if a.Worker != nil && a.Worker.Owner != "" && a.Worker.Owner != a.SessionID {
		if owner, found, err := s.Agent(a.Worker.Owner); err == nil && found {
			names[a.Worker.Owner] = owner.Profile.Name
		}
	}
	row := sessionRow(a, true, s.now(), func(name string) string { return names[name] })
	if row.ReportsTo, row.AlsoAnswersTo, err = s.sessionOrgLines(a); err != nil {
		return protocol.SessionGetResult{}, err
	}
	return protocol.SessionGetResult{Session: row}, nil
}

// sessionCountsByNode counts online sessions and running workers per machine.
func (s *Store) sessionCountsByNode() (map[string][2]int, error) {
	rows, err := dbsessions.On(s.db).SessionCountsByNode(stmtCtx)
	if err != nil {
		return nil, err
	}
	out := map[string][2]int{}
	for _, r := range rows {
		out[r.NodeID] = [2]int{int(r.Sessions), int(r.Workers)}
	}
	return out, nil
}

func (g *Gateway) nodeOnline(nodeID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.conns[nodeID]
	return ok
}

// machineCapability is the machine settings a row shows: the capability tags
// and the reserved flag the owner wrote for that machine.
type machineCapability struct {
	Tags     []string
	Reserved bool
}

// machineCapabilityOf reads one machine's machines.tags and machines.reserved
// from a snapshot. Callers read the snapshot once for a whole page.
func machineCapabilityOf(snap settings.Snapshot, nodeID string) machineCapability {
	where := settings.Where{Machine: nodeID}
	return machineCapability{Tags: snap.Strings("machines.tags", where), Reserved: snap.Bool("machines.reserved", where)}
}

func machineRow(n protocol.NodeView, online bool, counts [2]int, full bool, cap machineCapability) protocol.MachineRow {
	row := protocol.MachineRow{
		ID:             n.NodeID,
		Name:           n.Hostname,
		Online:         online,
		State:          machineStateName(n, online),
		Version:        n.Version,
		Harnesses:      []protocol.HarnessRow{},
		SessionsOnline: counts[0],
		WorkersRunning: counts[1],
		Tags:           append([]string{}, cap.Tags...),
		Reserved:       cap.Reserved,
	}
	if n.DownState != "" {
		row.Since = rfc3339(n.DownSince)
	}
	for _, h := range n.Harnesses {
		row.Harnesses = append(row.Harnesses, protocol.HarnessRow{Name: h.Name, Version: h.Version})
	}
	if full {
		row.OS = n.OS
		row.LastSeen = rfc3339(n.LastSeen)
	}
	return row
}

// machineStateName is the state a machine row shows. It reads the state
// nodesWithState decided, so the tool rows and the nodes list agree; a live
// link keeps Online true even when the row reads silent.
func machineStateName(n protocol.NodeView, online bool) string {
	if n.DownState != "" {
		return n.DownState
	}
	if online {
		return "online"
	}
	return "offline"
}

// FindMachines answers agent_machines_find.
func (g *Gateway) FindMachines(p protocol.MachinesFindRequest) (protocol.MachinesPage, error) {
	if slices.Contains(p.Include, "prices") {
		return g.findMachinePrices(p)
	}
	if p.Machine != "" {
		if len(p.Include) > 1 {
			return protocol.MachinesPage{}, fmt.Errorf("agent_machines_find takes at most one include category, because the cursor pages that category. Example: {\"machine\":\"research\",\"include\":[\"models\"]}")
		}
		res, err := g.MachineGet(context.Background(), protocol.MachineGetRequest{
			Machine:     p.Machine,
			Sort:        p.Sort,
			Include:     p.Include,
			Harness:     p.Harness,
			ModelFilter: p.ModelFilter,
			Limit:       p.Limit,
			Cursor:      p.Cursor,
			Caller:      p.Caller,
		})
		if err != nil {
			return protocol.MachinesPage{}, err
		}
		return protocol.MachinesPage{
			Items:       []protocol.MachineRow{res.Machine},
			Total:       1,
			Machine:     &res.Machine,
			Health:      &res.Health,
			Usage:       res.Usage,
			Requests:    res.Requests,
			Processes:   res.Processes,
			Models:      res.Models,
			Quotas:      res.Quotas,
			TrackRecord: res.TrackRecord,
		}, nil
	}
	online, err := checkOnline(p.Online, "any")
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	detail, err := checkDetail(p.Detail)
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	query := readQueryHash(struct {
		Online, Detail, Sort string
	}{online, detail, "name_id"})
	paging, err := newReadPaging(p.Caller, p.Cursor, query, p.Limit)
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	nodes, err := g.nodesWithState()
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	counts, err := g.store.sessionCountsByNode()
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	snap, err := g.store.SettingsSnapshot()
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	var rows []protocol.MachineRow
	for _, n := range nodes {
		up := n.Online
		if online != "any" && up != (online == "online") {
			continue
		}
		rows = append(rows, machineRow(n, up, counts[n.NodeID], detail == "full", machineCapabilityOf(snap, n.NodeID)))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if !strings.EqualFold(rows[i].Name, rows[j].Name) {
			return strings.ToLower(rows[i].Name) < strings.ToLower(rows[j].Name)
		}
		return rows[i].ID < rows[j].ID
	})
	total := len(rows)
	start, end, next := paging.page(total)
	page := protocol.MachinesPage{Items: []protocol.MachineRow{}, Total: total, NextCursor: next}
	page.Items = append(page.Items, rows[start:end]...)
	page.Note = pageNote(len(page.Items), total, next)
	return page, nil
}

// findMachinePrices answers include ["prices"]: the machine rows, narrowed by
// machine when one is named, with the prices view beside them. The view is
// built once for the whole answer and lists every machine, so it takes no other
// category. The rows page as usual; naming a machine keeps only its row.
func (g *Gateway) findMachinePrices(p protocol.MachinesFindRequest) (protocol.MachinesPage, error) {
	if len(p.Include) > 1 {
		return protocol.MachinesPage{}, fmt.Errorf("include prices takes no other category. Example: {\"include\":[\"prices\"]}")
	}
	prices, err := g.Prices(p.Project, p.Machine)
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	rows := protocol.MachinesFindRequest{Online: p.Online, Detail: p.Detail, Limit: p.Limit, Cursor: p.Cursor, Caller: p.Caller}
	if p.Machine != "" {
		rows.Limit, rows.Cursor = readMaxLimit, ""
	}
	page, err := g.FindMachines(rows)
	if err != nil {
		return protocol.MachinesPage{}, err
	}
	if p.Machine != "" {
		kept := page.Items[:0]
		for _, row := range page.Items {
			if equalFoldAny(row.Name, p.Machine) || equalFoldAny(row.ID, p.Machine) {
				kept = append(kept, row)
			}
		}
		page.Items, page.Total, page.NextCursor, page.Note = kept, len(kept), "", ""
	}
	page.Prices = prices
	return page, nil
}

// MachineGet answers agent_machines_find with one category.
func (g *Gateway) MachineGet(ctx context.Context, p protocol.MachineGetRequest) (protocol.MachineGetResult, error) {
	if len(p.Include) > 1 {
		return protocol.MachineGetResult{}, fmt.Errorf("agent_machines_find takes at most one include category, because the cursor pages that category. Example: {\"machine\":\"research\",\"include\":[\"models\"]}")
	}
	category := ""
	if len(p.Include) == 1 {
		category = p.Include[0]
		switch category {
		case "models", "quotas", "track_record", "processes":
		default:
			return protocol.MachineGetResult{}, fmt.Errorf("include must be processes, models, quotas or track_record. Example: {\"include\":[\"track_record\"]}")
		}
	}
	nodes, err := g.nodesWithState()
	if err != nil {
		return protocol.MachineGetResult{}, err
	}
	var node protocol.NodeView
	found := false
	for _, n := range nodes {
		if equalFoldAny(n.Hostname, p.Machine) || equalFoldAny(n.NodeID, p.Machine) {
			node, found = n, true
			break
		}
	}
	if !found {
		return protocol.MachineGetResult{}, fmt.Errorf("unknown machine %q; use agent_machines_find to find its name", p.Machine)
	}
	counts, err := g.store.sessionCountsByNode()
	if err != nil {
		return protocol.MachineGetResult{}, err
	}
	snap, err := g.store.SettingsSnapshot()
	if err != nil {
		return protocol.MachineGetResult{}, err
	}
	online := node.Online
	health, err := g.store.nodeHealth(node.NodeID, online)
	if err != nil {
		return protocol.MachineGetResult{}, err
	}
	out := protocol.MachineGetResult{Machine: machineRow(node, online, counts[node.NodeID], true, machineCapabilityOf(snap, node.NodeID)), Health: health}
	if category == "" {
		out.Usage = g.machineUsageNow(ctx, node, online)
		if g.reqs != nil {
			snap := g.reqs.snapshot(time.Now())
			snap.ClientErrors = g.clientErrs.snapshot(time.Now())
			out.Requests = &snap
		}
		return out, nil
	}
	query := readQueryHash(struct {
		Machine, Category, Harness, ModelFilter, Sort string
	}{node.NodeID, category, p.Harness, p.ModelFilter, p.Sort})
	paging, err := newReadPaging(p.Caller, p.Cursor, query, p.Limit)
	if err != nil {
		return protocol.MachineGetResult{}, err
	}
	switch category {
	case "processes":
		nc := g.conn(node.NodeID)
		if nc == nil {
			return out, fmt.Errorf("machine is offline")
		}
		raw, err := nc.request(ctx, "node.machine_processes", p, machineUsageWait)
		if err != nil {
			return out, err
		}
		rows, roster, err := decodeMachineProcesses(raw)
		if err != nil {
			return out, err
		}
		g.nameSessionProcessRows(rows)
		start, end, next := paging.page(len(rows))
		out.Processes = &protocol.MachineProcessPage{Items: rows[start:end], Total: len(rows), NextCursor: next, Roster: roster}

	case "models":
		live, err := g.liveModels(ctx, node, p.Harness, p.ModelFilter)
		if err != nil {
			return protocol.MachineGetResult{}, err
		}
		scores, err := g.store.scores()
		if err != nil {
			return protocol.MachineGetResult{}, err
		}
		var rows []protocol.MachineModelRow
		var harnessErrors []string
		// The login of a provider comes from the machine's inventory: the
		// live list names models only.
		inventory := map[string]protocol.HarnessInfo{}
		for _, h := range node.Harnesses {
			inventory[h.Name] = h
		}
		for _, h := range live.Harnesses {
			if h.Error != "" {
				if p.Harness != "" {
					return protocol.MachineGetResult{}, fmt.Errorf("machine %s could not list %s models live: %s", node.Hostname, h.Name, h.Error)
				}
				harnessErrors = append(harnessErrors, h.Name+": "+h.Error)
				continue
			}
			// The live read already applied the model filter.
			for _, id := range h.Models {
				row := protocol.MachineModelRow{Harness: h.Name, ID: id, Scores: protocol.ModelScoresFor(id, scores)}
				if inventory[h.Name].LoginMissing(id) {
					row.Login = protocol.LoginMissingLabel
				}
				rows = append(rows, row)
			}
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Harness != rows[j].Harness {
				return rows[i].Harness < rows[j].Harness
			}
			return rows[i].ID < rows[j].ID
		})
		total := len(rows)
		start, end, next := paging.page(total)
		page := &protocol.MachineModelPage{Items: []protocol.MachineModelRow{}, Total: total, NextCursor: next}
		page.Items = append(page.Items, rows[start:end]...)
		page.Note = pageNote(len(page.Items), total, next)
		if len(harnessErrors) > 0 {
			page.Note = strings.TrimSpace(fmt.Sprintf("%s Some harnesses could not list live: %s.", page.Note, strings.Join(harnessErrors, "; ")))
		}
		out.Models = page

	case "quotas":
		var rows []protocol.MachineQuotaRow
		omitted := 0
		if q := g.nodeQuotas(node.NodeID); q != nil {
			for _, provider := range q.Providers {
				if provider.Error != "" {
					omitted++
					continue
				}
				for _, w := range provider.Windows {
					window := w.Label
					if window == "" {
						window = w.ID
					}
					rows = append(rows, protocol.MachineQuotaRow{
						Provider: provider.Provider, Window: window,
						PercentUsed: w.PercentUsed, ResetsAt: rfc3339(w.ResetsAt),
					})
				}
			}
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Provider != rows[j].Provider {
				return rows[i].Provider < rows[j].Provider
			}
			return rows[i].Window < rows[j].Window
		})
		total := len(rows)
		start, end, next := paging.page(total)
		page := &protocol.MachineQuotaPage{Items: []protocol.MachineQuotaRow{}, Total: total, NextCursor: next}
		page.Items = append(page.Items, rows[start:end]...)
		page.Note = pageNote(len(page.Items), total, next)
		if omitted > 0 {
			page.Note = strings.TrimSpace(fmt.Sprintf("%s %d quota rows were omitted because their credential is missing or invalid.", page.Note, omitted))
		}
		out.Quotas = page

	case "track_record":
		tracks, err := g.store.TrackRecords(node.NodeID, protocol.TrackRecordDays*24*time.Hour)
		if err != nil {
			return protocol.MachineGetResult{}, err
		}
		var rows []protocol.MachineTrackRow
		for _, t := range tracks {
			if p.Harness != "" && !strings.EqualFold(t.Harness, p.Harness) {
				continue
			}
			if p.ModelFilter != "" && !strings.Contains(strings.ToLower(t.Model), strings.ToLower(p.ModelFilter)) {
				continue
			}
			row := protocol.MachineTrackRow{Harness: t.Harness, Model: t.Model, Runs: t.Runs,
				Complete: t.Complete, Partial: t.Partial, Failed: t.Failed, EarlyQuits: t.EarlyQuits}
			if t.MedianRunSeconds > 0 {
				row.MedianMinutes = float64(t.MedianRunSeconds) / 60
			}
			rows = append(rows, row)
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Harness != rows[j].Harness {
				return rows[i].Harness < rows[j].Harness
			}
			return rows[i].Model < rows[j].Model
		})
		total := len(rows)
		start, end, next := paging.page(total)
		page := &protocol.MachineTrackPage{Items: []protocol.MachineTrackRow{}, Total: total, NextCursor: next}
		page.Items = append(page.Items, rows[start:end]...)
		page.Note = pageNote(len(page.Items), total, next)
		out.TrackRecord = page

	}
	return out, nil
}

// FindProjects answers agent_projects_find.
func (s *Store) FindProjects(p protocol.ProjectsFindRequest) (protocol.ProjectsPage, error) {
	detail, err := checkDetail(p.Detail)
	if err != nil {
		return protocol.ProjectsPage{}, err
	}
	query := readQueryHash(struct {
		Name, Machine, Text, Detail, Sort string
	}{p.Name, p.Machine, p.Text, detail, "name_machine_folder"})
	paging, err := newReadPaging(p.Caller, p.Cursor, query, p.Limit)
	if err != nil {
		return protocol.ProjectsPage{}, err
	}
	projects, err := s.Projects(p.Name)
	if err != nil {
		return protocol.ProjectsPage{}, err
	}
	text := strings.ToLower(p.Text)
	var matched []protocol.ProjectView
	for _, project := range projects {
		if p.Machine != "" && !equalFoldAny(project.Hostname, p.Machine) && !equalFoldAny(project.NodeID, p.Machine) {
			continue
		}
		if text != "" {
			hay := strings.ToLower(strings.Join([]string{project.Name, project.DisplayName, project.Path,
				project.Remote, project.Hostname}, " "))
			if !strings.Contains(hay, text) {
				continue
			}
		}
		matched = append(matched, project)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if !strings.EqualFold(matched[i].Name, matched[j].Name) {
			return strings.ToLower(matched[i].Name) < strings.ToLower(matched[j].Name)
		}
		if !strings.EqualFold(matched[i].Hostname, matched[j].Hostname) {
			return strings.ToLower(matched[i].Hostname) < strings.ToLower(matched[j].Hostname)
		}
		return matched[i].Path < matched[j].Path
	})
	total := len(matched)
	start, end, next := paging.page(total)
	page := protocol.ProjectsPage{Items: []protocol.ProjectRow{}, Total: total, NextCursor: next}
	for _, project := range matched[start:end] {
		source := project.Source
		if source == "" {
			source = protocol.SourceSeen
		}
		row := protocol.ProjectRow{
			Name:           project.Name,
			DisplayName:    project.DisplayName,
			Machine:        project.Hostname,
			Folder:         project.Path,
			SessionsOnline: project.Online,
			SessionsTotal:  project.Sessions,
			Source:         source,
		}
		if detail == "full" {
			row.Remote = project.Remote
			row.DefaultBranch = project.DefaultBranch
		}
		page.Items = append(page.Items, row)
	}
	page.Note = pageNote(len(page.Items), total, next)
	return page, nil
}

// handleToolRead serves the read tools of the tool redesign. The second value
// says whether this hook handled the frame type.
func (g *Gateway) handleToolRead(ctx context.Context, nc *nodeConn, typ string, raw []byte) (data any, ok bool, err error) {
	switch typ {
	case "query.sessions_find":
		p, err := decode[protocol.SessionsFindRequest](raw)
		if err != nil {
			return nil, true, reject("bad query.sessions_find")
		}
		out, err := g.store.FindSessions(p)
		return out, true, err
	case "query.session_get":
		p, err := decode[protocol.SessionGetRequest](raw)
		if err != nil || strings.TrimSpace(p.Session) == "" {
			return nil, true, reject("bad query.session_get")
		}
		out, err := g.store.GetSession(p)
		return out, true, err
	case "query.machines_find":
		p, err := decode[protocol.MachinesFindRequest](raw)
		if err != nil {
			return nil, true, reject("bad query.machines_find")
		}
		out, err := g.FindMachines(p)
		return out, true, err
	case "query.machine_get":
		p, err := decode[protocol.MachineGetRequest](raw)
		if err != nil || strings.TrimSpace(p.Machine) == "" {
			return nil, true, reject("bad query.machine_get")
		}
		out, err := g.MachineGet(ctx, p)
		return out, true, err
	case "query.projects_find":
		p, err := decode[protocol.ProjectsFindRequest](raw)
		if err != nil {
			return nil, true, reject("bad query.projects_find")
		}
		out, err := g.store.FindProjects(p)
		return out, true, err
	case "query.projects_layout":
		p, err := decode[protocol.ProjectsLayoutRequest](raw)
		if err != nil {
			return nil, true, reject("bad query.projects_layout")
		}
		out, err := g.ProjectsLayout(ctx, p)
		return out, true, err
	}
	return nil, false, nil
}

// machineUsageWait is how long agent_machines_find waits for a machine's daemon
// to answer with its load and busiest processes.
const machineUsageWait = 15 * time.Second

// decodeMachineProcesses reads a daemon's node.machine_processes answer: an
// object with the rows and the Claude roster status, or, from an older daemon,
// the bare list of rows with no roster status.
func decodeMachineProcesses(raw []byte) ([]protocol.MachineProcessRow, *protocol.ClaudeRosterStatus, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' {
		var rows []protocol.MachineProcessRow
		return rows, nil, json.Unmarshal(trimmed, &rows)
	}
	var reply protocol.MachineProcessReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, nil, err
	}
	return reply.Items, reply.Roster, nil
}

// nameSessionOwners replaces the harness title a machine reported for a
// session's process with the name the gateway gave the session. A row names a
// session, so it shows the current agent-net name (decision 0024), never the
// title the machine discovered.
func (g *Gateway) nameSessionOwners(rows []protocol.MachineProcRow) {
	for i := range rows {
		g.nameSessionOwner(&rows[i])
	}
}

// nameSessionProcessRows is nameSessionOwners for the process page, whose rows
// carry a refusal and a user name as well.
func (g *Gateway) nameSessionProcessRows(rows []protocol.MachineProcessRow) {
	for i := range rows {
		g.nameSessionOwner(&rows[i].MachineProcRow)
	}
}

func (g *Gateway) nameSessionOwner(row *protocol.MachineProcRow) {
	if row.OwnerKind != protocol.ProcOwnerSession || row.OwnerID == "" {
		return
	}
	if n, err := dbsessions.On(g.store.db).SessionName(stmtCtx, row.OwnerID); err == nil && n != "" {
		row.Owner = n
	}
}

// machineUsageNow asks the machine's daemon for its load and top processes.
// An offline machine, an old daemon or a slow answer gives a note and never
// fails the call.
func (g *Gateway) machineUsageNow(ctx context.Context, node protocol.NodeView, online bool) *protocol.MachineUsageNow {
	nc := g.conn(node.NodeID)
	if !online || nc == nil {
		return &protocol.MachineUsageNow{Status: protocol.MachineUsageOffline, Note: "the machine is offline, so there is no live CPU or process reading"}
	}
	data, err := nc.request(ctx, "node.machine_usage", struct{}{}, machineUsageWait)
	if err != nil {
		note := "the machine did not give a usage reading: " + err.Error()
		if strings.Contains(err.Error(), "unknown frame type") {
			note = "the machine runs an agent-net version that cannot report its processes"
		}
		return &protocol.MachineUsageNow{Status: protocol.MachineUsageUnavailable, Note: note}
	}
	var u protocol.MachineUsageNow
	if json.Unmarshal(data, &u) != nil || u.Status == "" {
		return &protocol.MachineUsageNow{Status: protocol.MachineUsageUnavailable, Note: "the machine gave an unreadable usage reading"}
	}
	g.nameSessionOwners(u.Top)
	return &u
}
