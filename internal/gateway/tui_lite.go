package gateway

import (
	"slices"
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// workerReadResult filters, sorts, pages and projects worker rows for
// agent_workers_find before sending them over the link. WorkerFull adds the
// detail=full fields with long assessment text capped, and minimal name stubs
// are appended for the callers referenced by the returned rows.
func workerReadResult(agents []protocol.AgentView, p protocol.QueryAgents) protocol.AgentsResult {
	names := make(map[string]string, len(agents))
	startingWant, failedWant := stringSet(p.WorkerStartingIDs), stringSet(p.WorkerFailedIDs)
	var startingMatched, failedMatched []string
	matched := make([]protocol.AgentView, 0)
	for _, a := range agents {
		if a.Profile.Name != "" {
			names[a.SessionID] = a.Profile.Name
		}
		w := a.Worker
		if w == nil {
			continue
		}
		if startingWant[a.SessionID] {
			startingMatched = append(startingMatched, a.SessionID)
		}
		if p.WorkerOwner != "" && w.Owner != p.WorkerOwner ||
			p.WorkerState == "running" && !a.Online || p.WorkerState == "ended" && a.Online ||
			p.WorkerProject != "" && !strings.EqualFold(w.Project, p.WorkerProject) {
			continue
		}
		machine := a.Hostname
		if machine == "" {
			machine = a.NodeID
		}
		if p.WorkerMachine != "" && !strings.EqualFold(machine, p.WorkerMachine) && a.NodeID != p.WorkerMachine {
			continue
		}
		if !a.Online && failedWant[a.SessionID] {
			failedMatched = append(failedMatched, a.SessionID)
		}
		matched = append(matched, a)
	}
	total := len(matched)
	sort.SliceStable(matched, func(i, j int) bool {
		return protocol.WorkerSortKey(matched[i].Worker.StartedAt, matched[i].SessionID) >
			protocol.WorkerSortKey(matched[j].Worker.StartedAt, matched[j].SessionID)
	})
	if p.WorkerAfter != "" {
		start := 0
		for start < len(matched) && protocol.WorkerSortKey(matched[start].Worker.StartedAt, matched[start].SessionID) >= p.WorkerAfter {
			start++
		}
		matched = matched[start:]
	}
	if p.WorkerLimit > 0 && len(matched) > p.WorkerLimit+1 {
		matched = matched[:p.WorkerLimit+1]
	}
	out := make([]protocol.AgentView, 0, len(matched))
	present := make(map[string]bool, len(matched))
	for _, a := range matched {
		w := a.Worker
		task, _ := protocol.CapWorkerText(w.Task, protocol.WorkerReadTaskMax)
		title, _ := protocol.CapWorkerText(w.Title, protocol.WorkerReadTitleMax)
		v := protocol.AgentView{
			SessionID: a.SessionID, NodeID: a.NodeID, Hostname: a.Hostname,
			Harness: a.Harness, Model: a.Model, Online: a.Online,
			Worker: &protocol.WorkerInfo{Owner: w.Owner, Project: w.Project, StartedAt: w.StartedAt,
				Task: task, Title: title, DifficultyAsked: w.DifficultyAsked, DifficultyUsed: w.DifficultyUsed},
		}
		v.Profile.Name = a.Profile.Name
		if p.WorkerFull {
			assessment, _ := protocol.CapWorkerAssessment(w.Assessment)
			if assessment != nil && assessment == w.Assessment {
				cp := *assessment
				assessment = &cp
			}
			v.Worker.Cause, v.Worker.NotFamily, v.Worker.Assessment = w.Cause, slices.Clone(w.NotFamily), assessment
		}
		out = append(out, v)
		present[a.SessionID] = true
	}
	for _, a := range out {
		owner := a.Worker.Owner
		if owner == "" || present[owner] {
			continue
		}
		if name := names[owner]; name != "" {
			stub := protocol.AgentView{SessionID: owner}
			stub.Profile.Name = name
			out = append(out, stub)
		}
		present[owner] = true
	}
	return protocol.AgentsResult{
		Agents: out, WorkerPaged: p.WorkerLimit > 0, WorkerTotal: total,
		WorkerStartingMatched: startingMatched, WorkerFailedMatched: failedMatched,
	}
}

func stringSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	s := make(map[string]bool, len(ids))
	for _, id := range ids {
		s[id] = true
	}
	return s
}

// isEndedWorker reports whether a row is a worker that the TUI list screens
// drop. It matches sessionGroups (sessionEnded): offline, or an online row
// whose status already says ended, exited or offline. Offline non-worker
// sessions stay because the all-sessions view and wake use them.
func isEndedWorker(a protocol.AgentView) bool {
	if a.Worker == nil {
		return false
	}
	if !a.Online {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(a.Status)) {
	case "ended", "exited", "offline":
		return true
	}
	return false
}

// dropEndedWorkers returns a copy of agents without ended worker rows.
func dropEndedWorkers(agents []protocol.AgentView) []protocol.AgentView {
	out := make([]protocol.AgentView, 0, len(agents))
	for _, a := range agents {
		if isEndedWorker(a) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// liteAgentViews removes what no TUI list screen shows. The owner's TUI asks
// for it on every refresh; the full rows stay for every other reader. Call
// dropEndedWorkers first when the query is not a WorkerRead. The fields left
// out are read again by opening the session or its card, which goes through a
// different call. It also puts the rows in an order that a report from a
// session does not change (see the end of the function).
func liteAgentViews(agents []protocol.AgentView) {
	for i := range agents {
		a := &agents[i]
		a.NativeID = ""
		a.PeerTrust = false
		a.FirstSeen = 0
		a.LimitedReason = ""
		// The effective charter repeats the flat fields below and adds the
		// whole source list and rules. The TUI reads the graph for those.
		a.Charter.Effective = nil
		a.Charter.Rules = nil
		a.Profile.Capabilities = nil
		// The list draws the scores and labels of a worker's difficulty line.
		// The judge's reasons and the picker's note are the longest text of the
		// row, and the worker log shows them from its own call.
		if w := a.Worker; w != nil && w.Assessment != nil {
			as := *w.Assessment
			as.Reasons, as.PickerNote, as.Bottleneck = nil, "", ""
			as.JudgeHarness, as.JudgeModel, as.RulesVersion = "", "", ""
			w.Assessment = &as
		}
		// An online session reports every few seconds, so its exact last_seen
		// moves with every report and makes the whole list look new. The TUI
		// reads it only for "idle for over an hour" on an online session, and
		// shows the age of an offline one, whose value does not move. Online
		// rows keep the minute.
		//
		// last_active is the same: a busy session moves it each time its
		// harness does something (the daemon reports it at most every 30
		// seconds). With a few busy sessions the list never hashed the same
		// twice, so every poll got all rows. The TUI draws it as minutes and
		// hours and orders by it, so the minute is enough.
		if a.Online {
			a.LastSeen -= a.LastSeen % 60
			a.LastActive -= a.LastActive % 60
		}
	}
	// The store lists the newest report first, so a report moves a row up and
	// the list looks new. With last_seen at the minute, the rows of one minute
	// are in id order: a report inside the minute changes nothing. The TUI
	// orders its sessions itself (by activity).
	sort.SliceStable(agents, func(i, j int) bool {
		if agents[i].LastSeen != agents[j].LastSeen {
			return agents[i].LastSeen > agents[j].LastSeen
		}
		return agents[i].SessionID < agents[j].SessionID
	})
}

// liteChangeView removes the long parts of a list row: evidence notes and
// fields that the list does not draw, and change columns it does not read.
// The TUI reads the change in full when the owner opens it.
func liteChangeView(v *protocol.ChangeView) {
	c := &v.Change
	c.Machine = ""
	c.TargetBranch = ""
	c.BaseCommit = ""
	c.Uncommitted = false
	c.Difficulty = ""
	for i := range v.Steps {
		st := &v.Steps[i]
		st.Missing = nil
		if st.Evidence == nil {
			continue
		}
		// The view copies the record before it writes, so mutating it here
		// never reaches the stored evidence.
		e := *st.Evidence
		// The list shows the finding of a failed step and the note of one
		// that needs the owner. Every other note is for the detail screen.
		if e.Result != protocol.StepResultFail && e.Result != protocol.StepResultNeedsOwner {
			e.Note = ""
		}
		if len(e.Fields) > 0 {
			fields := map[string]string{}
			// These three are drawn in the list: the reconciliation kind in
			// the status line, and the CI run and release tag in the outcome.
			for _, key := range []string{"reconcile_kind", protocol.FieldRun, protocol.FieldTag} {
				if value, ok := e.Fields[key]; ok {
					fields[key] = value
				}
			}
			e.Fields = fields
		}
		e.ChangeID = ""
		e.Revision = 0
		e.ReportedBy = ""
		e.ByModelFamily = ""
		st.Evidence = &e
	}
}
