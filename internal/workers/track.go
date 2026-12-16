package workers

import (
	"database/sql"
	"math"
	"sort"
	"strings"
	"time"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// The model track record (decision 0022).

// workerTaskID reads a root recovered from an older continuation.
func (s *Store) WorkerTaskID(session string) (string, error) {
	id, err := dbworkers.WorkerTaskID(s.db, session)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

// RecordWorkerRun adds one ended worker run. The gateway calls it when a
// machine reports "worker.stopped".
func (s *Store) RecordWorkerRun(r protocol.WorkerRun) error {
	if r.NodeID == "" || r.Harness == "" || r.Outcome == "" {
		return reject("a worker run needs a node, a harness and an outcome")
	}
	switch r.Outcome {
	case protocol.OutcomeComplete, protocol.OutcomePartial, protocol.OutcomeFailed, protocol.OutcomeTimedOut, protocol.OutcomeStopped, protocol.OutcomeInfra:
	default:
		return reject("unknown worker outcome %q", r.Outcome)
	}
	if r.EndedAt == 0 {
		r.EndedAt = s.now().Unix()
	}
	if r.RunSeconds < 0 {
		r.RunSeconds = 0
	}
	if r.Continue < 0 {
		r.Continue = 0
	}
	if r.Fix < 0 {
		r.Fix = 0
	}
	if r.Midrun < 0 {
		r.Midrun = 0
	}
	if r.AutoContinue < 0 {
		r.AutoContinue = 0
	}
	var files, lines *int64
	complete := r.Complete
	early := false
	if e := r.Evidence; e != nil {
		fc, lc := int64(e.FilesChanged), int64(e.LinesChanged)
		files, lines = &fc, &lc
		early = e.EarlyQuit
		if complete == nil {
			complete = e.Complete
		}
		r.RunSeconds = e.RunSeconds
	}
	// The price book loads through the store's own handle, so it is read before
	// the transaction starts.
	book := s.PriceBook()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tokens, err := runUsageTx(tx, r.SessionID)
	if err != nil {
		return err
	}
	var cost *float64
	if p, _, ok := book.PriceOf(protocol.PickerModelKey(r.Harness, r.Model)); ok && !tokens.Zero() {
		c := p.Cost(tokens)
		cost = &c
	}
	err = dbworkers.InsertWorkerRun(tx, dbworkers.WorkerRunInsert{
		NodeID: r.NodeID, SessionID: r.SessionID, Harness: r.Harness, Model: r.Model, Outcome: r.Outcome,
		StartedAt: r.StartedAt, EndedAt: r.EndedAt, RunSeconds: r.RunSeconds, Continue: int64(r.Continue), Fix: int64(r.Fix),
		AutoContinue: int64(r.AutoContinue), Caller: r.Caller, CallerSessionID: r.CallerSessionID, Difficulty: r.Difficulty,
		Touches: strings.Join(r.Touches, ","), DifficultyUsed: r.DifficultyUsed, TaskID: r.TaskID, Midrun: int64(r.Midrun),
		FilesChanged: files, LinesChanged: lines, Complete: complete, EarlyQuit: early, Cause: causeOrUnknown(r.Cause),
		Tokens: tokens, Cost: cost, RunGeneration: int64(r.RunGeneration)})
	if err != nil {
		return err
	}
	if err := dbworkers.ClearWorkerRunActive(tx, r.SessionID, r.NodeID, r.RunGeneration); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.RefreshPicker()
}

// TrackRecords counts the worker runs of the last window, per harness and
// model. A nodeID keeps one machine's runs; empty counts every machine. It
// counts the rows of the copy of worker_runs that runsSnapshot keeps, so it
// does not scan the table.
func (s *Store) TrackRecords(nodeID string, window time.Duration) ([]protocol.TrackRecord, error) {
	if window <= 0 {
		window = protocol.TrackRecordDays * 24 * time.Hour
	}
	cut := s.now().Add(-window).Unix()
	snap, err := s.RunsSnapshot()
	if err != nil {
		return nil, err
	}
	type key struct{ harness, model string }
	order := []key{}
	byKey := map[key]*protocol.TrackRecord{}
	durations := map[key][]int64{}
	for _, r := range snap.since(cut) {
		if nodeID != "" && r.nodeID != nodeID {
			continue
		}
		k := key{r.harness, r.model}
		tr := byKey[k]
		if tr == nil {
			tr = &protocol.TrackRecord{Harness: r.harness, Model: r.model, Resumable: protocol.HarnessCanResume(r.harness)}
			byKey[k] = tr
			order = append(order, k)
		}
		tr.Runs++
		tr.Continue += r.cont
		tr.Fix += r.fix
		tr.AutoContinue += r.auto
		if r.early {
			tr.EarlyQuits++
		}
		switch r.outcome {
		case protocol.OutcomeComplete:
			tr.Complete++
		case protocol.OutcomePartial:
			tr.Partial++
		case protocol.OutcomeFailed:
			tr.Failed++
		case protocol.OutcomeTimedOut:
			tr.TimedOut++
		case protocol.OutcomeStopped:
			tr.Stopped++
		case protocol.OutcomeInfra:
			tr.Infra++
		}
		if r.runSeconds > 0 {
			durations[k] = append(durations[k], r.runSeconds)
		}
	}
	// The records come out by harness and then model, as the old query sorted
	// them. The text compare is byte by byte, as SQLite's default one.
	sort.Slice(order, func(i, j int) bool {
		if order[i].harness != order[j].harness {
			return order[i].harness < order[j].harness
		}
		return order[i].model < order[j].model
	})
	out := make([]protocol.TrackRecord, 0, len(order))
	for _, k := range order {
		tr := byKey[k]
		tr.MedianRunSeconds = median(durations[k])
		out = append(out, *tr)
	}
	return out, nil
}

// TrackRecord returns the record of one harness and model, or ok false when
// it has no runs in the window.
func (s *Store) TrackRecord(nodeID, harness, model string, window time.Duration) (*protocol.TrackRecord, bool, error) {
	all, err := s.TrackRecords(nodeID, window)
	if err != nil {
		return nil, false, err
	}
	for i := range all {
		if all[i].Harness == harness && all[i].Model == model {
			return &all[i], true, nil
		}
	}
	return nil, false, nil
}

// median returns the middle run time, or 0 when there is none.
func median(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	v := append([]int64(nil), values...)
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	m := len(v) / 2
	if len(v)%2 == 1 {
		return v[m]
	}
	return int64(math.Round(float64(v[m-1]+v[m]) / 2))
}

// WorkerSessionFacts reads the harness, model and start the gateway stored for
// a worker session. An older machine may send a worker.stopped without them.
func (s *Store) WorkerSessionFacts(sessionID string) (startedAt int64, harness, model string, ok bool, err error) {
	w, err := dbworkers.SessionWorkerFacts(s.db, sessionID)
	if err == sql.ErrNoRows {
		return 0, "", "", false, nil
	}
	if err != nil {
		return 0, "", "", false, err
	}
	return w.StartedAt / int64(time.Second), w.Harness, w.Model, true, nil
}

// workerRunModel is the model of a worker session's last run, which its
// machine reported from its own record: the model a continue or a resume
// starts again. The session's own model is what the harness said, and
// OpenCode says none. With no run, it is fallback.
func (s *Store) WorkerRunModel(sessionID, fallback string) (string, error) {
	m, err := dbworkers.LatestRunModel(s.db, sessionID)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	return m, nil
}

// RecentWorkerFailures returns models with a real failed run in the failure window.
// A stopped run is neutral and does not count as a model failure.
// FailuresTables are the tables RecentWorkerFailures reads. Keep it equal to the
// query there (see readThrough).
var FailuresTables = []string{"worker_runs"}

// RecentWorkerFailures returns the models that failed lately on a node. The read
// is kept until worker_runs is written, and never past the second it was read in:
// the failures are those of the last few hours by the clock. Each caller gets a
// copy.
func (s *Store) RecentWorkerFailures(nodeID, harness string) (map[string]bool, error) {
	v, err := s.readThrough("failures|"+nodeID+"|"+harness, FailuresTables, true, func() (any, error) {
		return s.recentWorkerFailuresRead(nodeID, harness)
	})
	if err != nil {
		return nil, err
	}
	return copyOf(v.(map[string]bool)), nil
}

func (s *Store) recentWorkerFailuresRead(nodeID, harness string) (map[string]bool, error) {
	models, err := dbworkers.FailedRunModels(s.db, nodeID, harness, protocol.OutcomeFailed, s.now().Add(-protocol.ModelFailureHours*time.Hour).Unix())
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, model := range models {
		out[model] = true
	}
	return out, nil
}

// recentEarlyQuitLevels keeps the ordinary failure window, scoped to the
// difficulty of each attempt. Existing failure scoring remains unchanged.
func (s *Store) RecentEarlyQuitLevels(node string) (map[string]map[string]bool, error) {
	levels, err := dbworkers.EarlyQuitLevels(s.db, node, s.now().Add(-protocol.ModelFailureHours*time.Hour).Unix())
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{}
	for _, l := range levels {
		key := l.Harness + "\x00" + l.Model
		if out[key] == nil {
			out[key] = map[string]bool{}
		}
		out[key][l.Difficulty] = true
	}
	return out, nil
}
