package mcpserver

// The worker read tool: agent_workers_find (tool redesign task 2b). Ordinary
// agents default to the workers they started; the CTO catalog default is
// anyone.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

type roWorkersFindIn struct {
	StartedBy string `json:"started_by"`
	State     string `json:"state"`
	Project   string `json:"project"`
	Machine   string `json:"machine"`
	Limit     int    `json:"limit"`
	Cursor    string `json:"cursor"`
	Detail    string `json:"detail"`
}

type roWorkerRow struct {
	Assessment *protocol.WorkerAssessment `json:"assessment,omitempty"`
	ID         string                     `json:"id"`
	Name       string                     `json:"name"`
	Task       string                     `json:"task"`
	Title      string                     `json:"title"`
	Machine    string                     `json:"machine"`
	Project    string                     `json:"project"`
	Harness    string                     `json:"harness"`
	Model      string                     `json:"model"`
	Difficulty string                     `json:"difficulty"`
	Caller     roSessionRefType           `json:"caller"`
	State      string                     `json:"state"`
	RunTime    string                     `json:"run_time"`
	Started    string                     `json:"started,omitempty"`
	Branch     string                     `json:"branch,omitempty"`
	// Cause is why the latest run failed or needed rework, shown by detail
	// full only. Empty when none is known.
	Cause string `json:"cause,omitempty"`
	// Position is the place of a queued start in the queue. Reason says why a
	// start waits or why it failed.
	Position   int    `json:"position,omitempty"`
	Reason     string `json:"reason,omitempty"`
	PickerNote string `json:"picker_note,omitempty"`
	// QuotaRead says in plain words what the worker's pick read of the quota
	// windows and what its run used (decision 0191). Detail full only.
	QuotaRead []string `json:"quota_read,omitempty"`
	NotFamily []string `json:"not_family,omitempty"`
	key       string
}

type roWorkersFindOut struct {
	Items      []roWorkerRow `json:"items"`
	Total      int           `json:"total"`
	NextCursor string        `json:"next_cursor,omitempty"`
	Note       string        `json:"note,omitempty"`
}

func addWorkerReadTools(s *mcp.Server, call Caller) {
	roAdd(s, "agent_workers_find", func(ctx context.Context, _ *mcp.CallToolRequest, in roWorkersFindIn) (*mcp.CallToolResult, roWorkersFindOut, error) {
		out, err := roForward[roWorkersFindOut](ctx, call, protocol.MethodWorkersFind, in)
		return nil, out, err
	})
}

func roFindWorkers(ctx context.Context, call Caller, in roWorkersFindIn) (roWorkersFindOut, error) {
	startedBy := in.StartedBy
	if startedBy == "" {
		startedBy = "me"
	}
	switch startedBy {
	case "me", "anyone":
	default:
		return roWorkersFindOut{}, fmt.Errorf("started_by must be me or anyone, not %q. Example: {\"started_by\":\"anyone\"}", in.StartedBy)
	}
	state := in.State
	if state == "" {
		state = "running"
	}
	switch state {
	case "running", "ended", "any":
	default:
		return roWorkersFindOut{}, fmt.Errorf("state must be running, ended or any, not %q. Example: {\"state\":\"any\"}", in.State)
	}
	full, err := roDetail(in.Detail)
	if err != nil {
		return roWorkersFindOut{}, err
	}
	limit, err := roLimit(in.Limit)
	if err != nil {
		return roWorkersFindOut{}, err
	}
	caller, err := roWhoAmI(ctx)
	if err != nil {
		return roWorkersFindOut{}, err
	}
	filters := roFilterKey(struct {
		StartedBy, State, Project, Machine, Detail string
	}{startedBy, state, in.Project, in.Machine, in.Detail})
	after, err := roDecodeCursor(in.Cursor, "agent_workers_find", caller.SessionID, filters)
	if err != nil {
		return roWorkersFindOut{}, err
	}

	pending, err := roPendingStarts(ctx, call)
	if err != nil {
		return roWorkersFindOut{}, err
	}
	// A worker whose start failed is one row: the worker, marked failed.
	failed := map[string]protocol.PendingStart{}
	var startingIDs, failedIDs []string
	for _, s := range pending.Starts {
		if s.State == protocol.StartStarting && s.SessionID != "" {
			startingIDs = append(startingIDs, s.SessionID)
		}
		if s.State == protocol.StartFailed && s.SessionID != "" {
			failed[s.SessionID] = s
			failedIDs = append(failedIDs, s.SessionID)
		}
	}

	query := protocol.QueryAgents{WorkerRead: true}
	if full {
		owner := ""
		if startedBy == "me" {
			owner = caller.SessionID
		}
		query = protocol.QueryAgents{
			WorkerReadFull:    true,
			WorkerOwner:       owner,
			WorkerState:       state,
			WorkerProject:     in.Project,
			WorkerMachine:     in.Machine,
			WorkerAfter:       after,
			WorkerLimit:       limit,
			WorkerStartingIDs: startingIDs,
			WorkerFailedIDs:   failedIDs,
		}
	}
	agentRes, err := roWorkerAgentList(ctx, call, query)
	if err != nil {
		return roWorkersFindOut{}, err
	}
	agents := agentRes.Agents
	names := roNames(agents, caller.Sessions)

	startingMatched := roStringSet(agentRes.WorkerStartingMatched)
	failedMatched := roStringSet(agentRes.WorkerFailedMatched)
	rows := make([]roWorkerRow, 0, len(agents))
	workers := map[string]bool{}
	for _, agent := range agents {
		if agent.Worker == nil {
			continue
		}
		workers[agent.SessionID] = true
		if startedBy == "me" && agent.Worker.Owner != caller.SessionID {
			continue
		}
		if state == "running" && !agent.Online || state == "ended" && agent.Online {
			continue
		}
		if in.Project != "" && !strings.EqualFold(agent.Worker.Project, in.Project) {
			continue
		}
		machine := agent.Hostname
		if machine == "" {
			machine = agent.NodeID
		}
		if in.Machine != "" && !strings.EqualFold(machine, in.Machine) && agent.NodeID != in.Machine {
			continue
		}
		row, _ := roWorkerRowOf(agent, names, full)
		if full && !agentRes.WorkerPaged {
			row.Task, _ = protocol.CapWorkerText(row.Task, protocol.WorkerReadTaskMax)
			row.Title, _ = protocol.CapWorkerText(row.Title, protocol.WorkerReadTitleMax)
			row.Assessment, _ = protocol.CapWorkerAssessment(row.Assessment)
			if row.Assessment != nil {
				row.PickerNote = row.Assessment.PickerNote
			}
		}
		if s, ok := failed[agent.SessionID]; ok && !agent.Online {
			row.State, row.Reason = protocol.StartFailed, s.Reason
			delete(failed, agent.SessionID)
		}
		rows = append(rows, row)
	}
	extraPending := 0
	for _, s := range pending.Starts {
		// A start with a worker record is that worker's row above.
		if s.State == protocol.StartStarting && (workers[s.SessionID] || startingMatched[s.SessionID]) ||
			s.State == protocol.StartFailed && s.SessionID != "" && (failedMatched[s.SessionID] || failed[s.SessionID].ID != s.ID) {
			continue
		}
		// A start row names no machine, so a machine filter drops it.
		if startedBy == "me" && s.Owner != caller.SessionID || in.Machine != "" ||
			state == "running" && s.State == protocol.StartFailed || state == "ended" && s.State != protocol.StartFailed ||
			in.Project != "" && !strings.EqualFold(s.Project, in.Project) {
			continue
		}
		rows = append(rows, roPendingRow(s, names, full))
		extraPending++
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].key > rows[j].key })
	page, next := roWindow(rows, limit, after, true, func(row roWorkerRow) string { return row.key })
	if full {
		roAddQuotaRead(ctx, call, page)
	}
	total := len(rows)
	if agentRes.WorkerPaged {
		total = agentRes.WorkerTotal + extraPending
	}
	out := roWorkersFindOut{Items: page, Total: total}
	if next != "" {
		out.NextCursor = roEncodeCursor(roCursor{Tool: "agent_workers_find", Caller: caller.SessionID, Filters: filters, After: next})
		out.Note = roPageNote("workers")
	}
	if pending.Unread != "" {
		out.Note = strings.TrimSpace(out.Note + " Queued, starting and failed starts could not be read from the gateway (" +
			pending.Unread + "), so this list may miss some.")
	}
	return out, nil
}

func roWorkerAgentList(ctx context.Context, call Caller, query protocol.QueryAgents) (protocol.AgentsResult, error) {
	raw, err := call(ctx, "list", query)
	if err != nil {
		return protocol.AgentsResult{}, err
	}
	var result protocol.AgentsResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return protocol.AgentsResult{}, err
	}
	return result, nil
}

func roStringSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// roPendingStarts reads the starts that have no worker yet.
func roPendingStarts(ctx context.Context, call Caller) (protocol.PendingStarts, error) {
	var result protocol.PendingStarts
	raw, err := call(ctx, protocol.MethodPendingStarts, struct{}{})
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(raw, &result)
	return result, err
}

func roPendingRow(s protocol.PendingStart, names map[string]string, full bool) roWorkerRow {
	name := s.Title
	if name == "" {
		name = s.ID
	}
	row := roWorkerRow{
		ID: s.ID, Name: name, Title: name, Project: s.Project, Harness: s.Harness, Model: s.Model,
		Caller: roSessionRef(s.Owner, roName(names, s.Owner, s.Owner)),
		State:  s.State, Position: s.Position, Reason: s.Reason,
		key: fmt.Sprintf("%020d|%s", s.At, s.ID),
	}
	if full {
		row.Started = roUnixText(s.At)
	}
	return row
}

// roWorkerRowOf builds one worker row from an agent record, the same way
// agent_workers_find does. full adds the start time.
func roWorkerRowOf(agent protocol.AgentView, names map[string]string, full bool) (roWorkerRow, bool) {
	if agent.Worker == nil {
		return roWorkerRow{}, false
	}
	machine := agent.Hostname
	if machine == "" {
		machine = agent.NodeID
	}
	difficulty := agent.Worker.DifficultyUsed
	if difficulty == "" {
		difficulty = agent.Worker.DifficultyAsked
	}
	name := agent.Profile.Name
	if name == "" {
		name = agent.SessionID
	}
	row := roWorkerRow{
		ID: agent.SessionID, Name: name, Task: agent.Worker.Task,
		Title: protocol.WorkerTitle(agent.Worker.Title, agent.Worker.Task, name), Machine: machine,
		Project: agent.Worker.Project, Harness: agent.Harness, Model: agent.Model,
		Difficulty: difficulty,
		Caller:     roSessionRef(agent.Worker.Owner, roName(names, agent.Worker.Owner, agent.Worker.Owner)),
		State:      "ended",
		RunTime:    roRunTime(agent.Worker.StartedAt, agent.Online),
		key:        protocol.WorkerSortKey(agent.Worker.StartedAt, agent.SessionID),
	}
	if agent.Online {
		row.State = "running"
	}
	if full {
		row.Assessment = agent.Worker.Assessment
		row.Started = roUnixText(agent.Worker.StartedAt)
		row.Cause = agent.Worker.Cause
		if agent.Worker.Assessment != nil {
			row.PickerNote = agent.Worker.Assessment.PickerNote
		}
		if len(agent.Worker.NotFamily) > 0 {
			row.NotFamily = agent.Worker.NotFamily
		}
	}
	return row, true
}

// roAddQuotaRead fills the quota read of the workers on the page, with one
// read for the page only. A gateway that does not keep it leaves it out.
func roAddQuotaRead(ctx context.Context, call Caller, page []roWorkerRow) {
	if len(page) == 0 {
		return
	}
	ids := make([]string, len(page))
	for i, row := range page {
		ids[i] = row.ID
	}
	raw, err := call(ctx, "pick_quota", protocol.QueryPickQuota{Sessions: ids})
	if err != nil {
		return
	}
	var result protocol.PickQuotaResult
	if json.Unmarshal(raw, &result) != nil {
		return
	}
	for i := range page {
		page[i].QuotaRead = result.Picks[page[i].ID].Lines
	}
}

// roWorkerByID reads one worker the way agent_workers_find would show it.
func roWorkerByID(ctx context.Context, call Caller, id string) (roWorkerRow, bool) {
	if id == "" {
		return roWorkerRow{}, false
	}
	agents, err := roAgentList(ctx, call)
	if err != nil {
		return roWorkerRow{}, false
	}
	names := roNames(agents, nil)
	for _, agent := range agents {
		if agent.SessionID != id {
			continue
		}
		return roWorkerRowOf(agent, names, true)
	}
	return roWorkerRow{}, false
}

// workerRowMap turns a worker row into the catalog worker object.
func workerRowMap(row roWorkerRow) map[string]any {
	raw, _ := json.Marshal(row)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// callerRef names the session that is calling, for a worker result whose
// record is not in the gateway list yet. The local daemon knows the harness
// title of the session, which stays behind when the owner renames it, so the
// name comes from the agent list, the source the reads use, when it has the
// session.
func callerRef(ctx context.Context, call Caller) (roSessionRefType, bool) {
	caller, err := roWhoAmIFromInfo(ctx, call)
	if err != nil {
		return roSessionRefType{}, false
	}
	name := caller.Name
	if agents, err := roAgentList(ctx, call); err == nil {
		name = roName(roNames(agents, nil), caller.SessionID, name)
	}
	return roSessionRef(caller.SessionID, name), true
}
