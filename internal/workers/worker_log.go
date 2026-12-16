package workers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// workerLogTables are the tables workerLogRead reads: the runs, the notices
// that a run's lookup finds (messages), and the agent rows of the workers
// (agentListTables, which covers the session, node and caller profile). Keep it
// equal to those queries (see readThrough).
var WorkerLogOwnTables = []string{"worker_runs", "messages", "worker_defects", "model_prices", "graph_edges"}

// WorkerLog combines ended runs and current starts, with a hard owner-view limit.
//
// The read is kept until one of workerLogTables is written, but never past the
// second it was read in: a running worker's time and the windows of the agent
// rows depend on the clock. Each caller gets a copy.
func (s *Store) WorkerLog(limit int) ([]protocol.WorkerLogEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	v, err := s.readThrough("worker_log|"+strconv.Itoa(limit), s.deps.WorkerLogTables, true, func() (any, error) { return s.workerLogRead(limit) })
	if err != nil {
		return nil, err
	}
	return copyOf(v.([]protocol.WorkerLogEntry)), nil
}

func (s *Store) workerLogRead(limit int) ([]protocol.WorkerLogEntry, error) {
	// worker_runs.started_at is Unix seconds. An assessment's started_at is
	// Unix nanoseconds; the join below converts explicitly.
	stored, err := dbworkers.WorkerLogRows(s.db, limit)
	if err != nil {
		return nil, err
	}
	out := []protocol.WorkerLogEntry{}
	type runRow struct {
		entry    protocol.WorkerLogEntry
		callerID string
		tokens   protocol.RunTokens
		cost     sql.NullFloat64
	}
	var runs []runRow
	for _, r := range stored {
		e := protocol.WorkerLogEntry{SessionID: r.SessionID, NodeID: r.NodeID, Hostname: r.Hostname,
			Project: r.Project, Harness: r.Harness, Model: r.Model, Title: r.Title, Difficulty: r.Difficulty,
			Status: r.Outcome, StartedAt: r.StartedAt, RunSeconds: r.RunSeconds, EndedAt: r.EndedAt}
		switch e.Status {
		case protocol.OutcomeComplete:
			e.Status = "done"
		case protocol.OutcomePartial:
			e.Status = "blocked"
		case protocol.OutcomeTimedOut:
			e.Status = "timed out"
		}
		runs = append(runs, runRow{entry: e, callerID: r.CallerSessionID, tokens: r.Tokens, cost: r.Cost})
	}
	seenCallers := map[string]bool{}
	var callerIDs []string
	for _, run := range runs {
		if run.callerID != "" && !seenCallers[run.callerID] {
			seenCallers[run.callerID] = true
			callerIDs = append(callerIDs, run.callerID)
		}
	}
	briefDefects, err := s.briefDefectsByCaller(callerIDs)
	if err != nil {
		return nil, err
	}
	// Many runs share a caller: look each one up once.
	type callerName struct{ name, host string }
	callers := map[string]callerName{}
	workerCaller := func(id string) (string, string, error) {
		if c, ok := callers[id]; ok {
			return c.name, c.host, nil
		}
		name, host, err := s.workerCaller(id)
		if err == nil {
			callers[id] = callerName{name, host}
		}
		return name, host, err
	}
	book := s.PriceBook()
	for _, run := range runs {
		r := run.entry
		if t := run.tokens; !t.Zero() {
			r.Tokens = &t
			// A run that ended before any price was listed has no stored cost.
			p, known, ok := book.PriceOf(protocol.PickerModelKey(r.Harness, r.Model))
			r.PriceUnknown = ok && !known
			if run.cost.Valid {
				r.Cost = run.cost.Float64
			} else if ok {
				r.Cost = p.Cost(t)
			}
		}
		r.BriefDefects = briefDefects[run.callerID]
		if r.Caller, r.CallerHost, err = workerCaller(run.callerID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	// Only the stored fields of online workers are used below.
	agents, err := s.deps.AgentsBase(protocol.QueryAgents{IncludeOwners: true, OnlineOnly: true})
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		if a.Worker == nil || !a.Online {
			continue
		}
		w := a.Worker
		// A stopped report can arrive before the session is marked offline.
		ended := false
		for _, r := range out {
			if r.SessionID == a.SessionID && r.StartedAt == w.StartedAt {
				ended = true
				break
			}
		}
		if ended {
			continue
		}
		caller, callerHost, err := workerCaller(w.Owner)
		if err != nil {
			return nil, err
		}
		out = append(out, protocol.WorkerLogEntry{SessionID: a.SessionID, NodeID: a.NodeID, Hostname: a.Hostname, Project: w.Project, Harness: a.Harness, Model: a.Model, Title: protocol.WorkerTitle(w.Title, w.Task, "-"), Difficulty: w.DifficultyUsed, Status: "running", StartedAt: w.StartedAt, RunSeconds: max(s.now().Unix()-w.StartedAt, 0), Assessment: w.Assessment, Caller: caller, CallerHost: callerHost, BriefDefects: briefDefects[w.Owner]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	if len(out) > limit {
		out = out[:limit]
	}
	lookups, err := s.workerRunLookups(out)
	if err != nil {
		return nil, err
	}
	for i := range out {
		r := &out[i]
		lookup := lookups[i]
		if lookup.assessment.Valid {
			var a protocol.WorkerAssessment
			if err = json.Unmarshal([]byte(lookup.assessment.String), &a); err != nil {
				return nil, err
			}
			r.Assessment = &a
			r.ModelNote = a.PickerNote
			if r.Difficulty == "" {
				r.Difficulty = a.PickerLabel
				if r.Difficulty == "" {
					r.Difficulty = a.Label
				}
			}
		}

		if r.Status != "running" {
			body := lookup.notice.String
			for _, line := range strings.Split(strings.Split(body, protocol.ReportMarker)[0], "\n") {
				if strings.HasPrefix(line, "worker: ") {
					if _, title, ok := strings.Cut(line, " · "); ok {
						r.Title = title
					}
				}
				if strings.HasPrefix(line, "note: ") {
					r.Failure = strings.TrimPrefix(line, "note: ")
				}
			}
		}
	}
	return out, nil
}

// briefDefectsByCaller counts the brief defects charged to each of the given
// briefing sessions. One statement for the whole log.
func (s *Store) briefDefectsByCaller(callers []string) (map[string]int, error) {
	return dbworkers.BriefDefectsByCallers(s.db, callers)
}

// workerCaller resolves the caller session of a run to the name and machine
// the owner sees. The owner's pseudo-session and the CTO keep their short
// names; a missing or deleted session reads empty.
func (s *Store) workerCaller(id string) (name, host string, err error) {
	if id == "" {
		return "", "", nil
	}
	caller, err := dbworkers.WorkerCaller(s.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	sessionName := caller.Name
	switch {
	case protocol.IsOwner(caller.Harness):
		sessionName = "owner"
	case caller.Harness == "cto":
		sessionName = "CTO"
	}
	return sessionName, caller.Hostname, nil
}

// workerRunLookup is what one run of the log needs besides its own row.
type workerRunLookup struct {
	assessment sql.NullString // the assessment, as JSON
	notice     sql.NullString // the body of the worker's final notice
}

// workerRunLookups finds, for every entry, its assessment and its notice in one
// statement. The log has up to 200 entries, and a statement per lookup costs
// more than the lookup.
//
// An assessment's started_at is Unix nanoseconds, taken when the judge was
// asked a few seconds before the run, while worker_runs.started_at is Unix
// seconds. The latest assessment at or before the run's start plus a small
// margin matches the run, never one from a later start. Continuations reuse a
// session, so the start matters, not only the session. A running entry has no
// notice yet.
func (s *Store) workerRunLookups(entries []protocol.WorkerLogEntry) ([]workerRunLookup, error) {
	out := make([]workerRunLookup, len(entries))
	if len(entries) == 0 {
		return out, nil
	}
	lookups := make([]dbworkers.RunLookup, len(entries))
	for i, r := range entries {
		lookups[i] = dbworkers.RunLookup{Session: r.SessionID, StartedAt: r.StartedAt, EndedAt: r.EndedAt, Running: r.Status == "running"}
	}
	stored, err := dbworkers.WorkerRunLookups(s.db, lookups)
	if err != nil {
		return nil, err
	}
	for i, l := range stored {
		out[i] = workerRunLookup{assessment: l.Assessment, notice: l.Notice}
	}
	return out, nil
}
