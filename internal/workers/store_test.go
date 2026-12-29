package workers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	_ "modernc.org/sqlite"
)

// openTestStore makes a worker store over a temp database with the real schema.
func openTestStore(t *testing.T, tweak func(*StoreDeps)) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "workers.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	deps := StoreDeps{
		Now: func() time.Time { return now },
		Logf: func(string, ...any) {
		},
		Settings:       func() (settings.Snapshot, error) { return settings.Snapshot{}, nil },
		SetOwnerTx:     testSetOwnerTx,
		SettingsNotify: func() {},
		AgentsBase: func(protocol.QueryAgents) ([]protocol.AgentView, error) {
			return nil, nil
		},
		FailedStepsBySession: func() (map[string]map[string]int, error) { return nil, nil },
		WeeklyReleases:       func(int64, int64) ([]ReleaseTag, error) { return nil, nil },
	}
	if tweak != nil {
		tweak(&deps)
	}
	return NewStore(db, deps)
}

// testSetOwnerTx stores an owner value the way the gateway does, in the
// caller's transaction, and says whether the stored value changed.
func testSetOwnerTx(tx *sql.Tx, key string, v any, actor string) (bool, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return false, err
	}
	var old string
	switch err := tx.QueryRow(`SELECT value FROM setting_values
		WHERE key=? AND level='network' AND scope='network' AND item=''`, key).Scan(&old); {
	case err == nil && old == string(raw):
		return false, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	_, err = tx.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES(?,'network','network','',?,1)
		ON CONFLICT(key,level,scope,item) DO UPDATE SET value=excluded.value, revision=revision+1`, key, string(raw))
	return true, err
}

// A run stores the cost its tokens have at the prices, and rebuilds the picker
// table.
func TestRecordWorkerRunRefreshesPickerAndPricesCost(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, nil)
	if err := s.ReplacePrices([]protocol.ModelPrice{{ID: "pi/m", Prompt: 2e-6, Completion: 4e-6}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker)
		VALUES('s_run','n','pi','n_run',0,'{"usage":{"in":1000000,"out":0}}')`); err != nil {
		t.Fatal(err)
	}
	before := s.PickerTable().Revision
	if err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: "n", SessionID: "s_run", Harness: "pi", Model: "m",
		Outcome: protocol.OutcomeComplete, StartedAt: 1, EndedAt: 2}); err != nil {
		t.Fatal(err)
	}
	if after := s.PickerTable().Revision; after <= before {
		t.Fatalf("picker revision %d did not move past %d", after, before)
	}
	var cost sql.NullFloat64
	if err := s.db.QueryRow(`SELECT cost_usd FROM worker_runs WHERE session_id='s_run'`).Scan(&cost); err != nil {
		t.Fatal(err)
	}
	if !cost.Valid || cost.Float64 != 2 {
		t.Fatalf("stored cost = %+v, want 2", cost)
	}
	if got, known, ok := s.RunCost("pi/m", protocol.RunTokens{In: 1000000}); !ok || !known || got != 2 {
		t.Fatalf("RunCost = %v %v %v, want 2 true true", got, known, ok)
	}
}

// A start another call is relaying comes back as retryable, so the caller
// retries instead of failing.
func TestVerifyStartReturnsRetryableRejectionWhileStarting(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, nil)
	if err := s.TrackWorkerStart("ref_1", "n", "s_owner", "shop", "pi", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE worker_starts SET state='starting' WHERE ref='ref_1'`); err != nil {
		t.Fatal(err)
	}
	_, err := s.VerifyStart("n", "ref_1", "s_owner", "s_worker")
	var retry protocol.RetryableError
	if !errors.As(err, &retry) {
		t.Fatalf("VerifyStart error = %v, want a protocol.RetryableError", err)
	}
}

// A model a machine cannot run stays out until its harness inventory clears the
// marks.
func TestModelUnavailableLifecycle(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, nil)
	s.MarkModelUnavailable("n", "pi", "m", "no login")
	if failure, ok := s.ModelUnavailable("n", "pi", "m"); !ok || failure != "no login" {
		t.Fatalf("model unavailable = %q %v, want the failure", failure, ok)
	}
	s.ClearModelsUnavailable("n")
	if failure, ok := s.ModelUnavailable("n", "pi", "m"); ok || failure != "" {
		t.Fatalf("after the inventory, model unavailable = %q %v, want no mark", failure, ok)
	}
}

// One owner score write replaces the stored score in one transaction, and the
// profile roster writes through the same owner-value seam.
func TestSetModelScoreAndProfilesSingleTx(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, nil)
	score := 42.0
	out, err := s.SetModelScore("pi/m", "", &score, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Match != "pi/m" || out[0].Score != 42 {
		t.Fatalf("SetModelScore = %+v", out)
	}
	stored, err := s.Scores()
	if err != nil || len(stored) != 1 || stored[0].Score != 42 {
		t.Fatalf("stored scores = %+v, %v", stored, err)
	}
	if out, err := s.SetModelScore("pi/m", "", nil, "owner"); err != nil || len(out) != 0 {
		t.Fatalf("clearing the score = %+v, %v", out, err)
	}
	profile := protocol.WorkerProfile{Name: "pi m", Harness: "pi", Model: "m"}
	if err := s.AddWorkerProfile(profile, "owner"); err != nil {
		t.Fatal(err)
	}
	profiles, err := s.WorkerProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Name != "pi m" {
		t.Fatalf("profiles = %+v, %v", profiles, err)
	}
	if err := s.RemoveWorkerProfile("pi m", "owner"); err != nil {
		t.Fatal(err)
	}
	if profiles, err := s.WorkerProfiles(); err != nil || len(profiles) != 0 {
		t.Fatalf("after remove, profiles = %+v, %v", profiles, err)
	}
}

// Owner score overrides are keyed by model and effort, so setting one effort
// leaves the others, and clearing one effort removes only that one.
func TestSetModelScoreByEffort(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, nil)
	scores := map[string]float64{"medium": 49, "high": 54, "xhigh": 57}
	for effort, value := range scores {
		score := value
		if _, err := s.SetModelScore("claude-sonnet-5-6", effort, &score, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Scores()
	if err != nil || len(got) != 3 {
		t.Fatalf("stored scores = %+v, %v", got, err)
	}
	for _, entry := range got {
		if entry.Match != "claude-sonnet-5-6" || scores[entry.Effort] == 0 || entry.Score != scores[entry.Effort] || entry.Source != "owner" {
			t.Fatalf("stored score = %+v", entry)
		}
	}
	// A new score for one effort replaces only that effort.
	score := 55.0
	if _, err := s.SetModelScore("claude-sonnet-5-6", "high", &score, "owner"); err != nil {
		t.Fatal(err)
	}
	got, err = s.Scores()
	if err != nil || len(got) != 3 {
		t.Fatalf("after updating high = %+v, %v", got, err)
	}
	// Clearing high leaves medium and xhigh.
	if out, err := s.SetModelScore("claude-sonnet-5-6", "high", nil, "owner"); err != nil || len(out) != 2 {
		t.Fatalf("clearing high = %+v, %v", out, err)
	}
	got, err = s.Scores()
	if err != nil || len(got) != 2 {
		t.Fatalf("after clearing high = %+v, %v", got, err)
	}
	for _, entry := range got {
		if entry.Effort == "high" {
			t.Fatalf("high was not cleared: %+v", got)
		}
	}
	// An override with no effort is its own entry and does not replace an effort.
	any := 45.0
	if _, err := s.SetModelScore("claude-sonnet-5-6", "", &any, "owner"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Scores(); err != nil || len(got) != 3 {
		t.Fatalf("with a no-effort override = %+v, %v", got, err)
	}
	if out, err := s.SetModelScore("claude-sonnet-5-6", "medium", nil, "owner"); err != nil || len(out) != 2 {
		t.Fatalf("clearing medium = %+v, %v", out, err)
	}
}

// A changed model score tells settings watchers once after the commit. Writing
// the same score again changes nothing, so it stays quiet.
func TestSetModelScoreNotifiesOnlyWhenChanged(t *testing.T) {
	t.Parallel()
	notified := 0
	s := openTestStore(t, func(d *StoreDeps) {
		d.SettingsNotify = func() { notified++ }
	})
	score := 42.0
	if _, err := s.SetModelScore("pi/m", "", &score, "owner"); err != nil {
		t.Fatal(err)
	}
	if notified != 1 {
		t.Fatalf("notified %d times after a changed score, want 1", notified)
	}
	if _, err := s.SetModelScore("pi/m", "", &score, "owner"); err != nil {
		t.Fatal(err)
	}
	if notified != 1 {
		t.Fatalf("notified %d times after the same score again, want 1", notified)
	}
}

// An automatic defect is recorded through the delivery seam and attaches to the
// worker's run.
func TestAutoDefectAndFixDefectViaDeliverySeam(t *testing.T) {
	t.Parallel()
	change := protocol.Change{ID: "ch_fix", State: protocol.ChangeMerged,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginWorker, SessionID: "s_w"}}
	s := openTestStore(t, func(d *StoreDeps) {
		d.LookupChangeTx = func(tx *sql.Tx, id string) (protocol.Change, bool, error) {
			if id != change.ID {
				return protocol.Change{}, false, nil
			}
			return change, true, nil
		}
	})
	if err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: "n", SessionID: "s_w", Harness: "pi", Model: "m",
		Outcome: protocol.OutcomeComplete, StartedAt: 1, EndedAt: 2, Caller: "s_c"}); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := s.FixDefectTx(tx, "ch_fix", 0)
	if err != nil || !recorded {
		t.Fatalf("FixDefectTx = %v, %v", recorded, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	report := protocol.Change{ID: "ch_test", Origin: protocol.ChangeOrigin{Kind: protocol.OriginWorker, SessionID: "s_w"}}
	tx, err = s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	recorded, err = s.AutoDefectFromReport(tx, report, protocol.Evidence{Step: protocol.StepTest, Result: protocol.StepResultFail, Revision: 1})
	if err != nil || !recorded {
		t.Fatalf("AutoDefectFromReport = %v, %v", recorded, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(`SELECT auto_kind, severity FROM worker_defects WHERE session_id='s_w' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var kind string
		var severity int
		if err := rows.Scan(&kind, &severity); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, kind)
	}
	if len(kinds) != 2 || kinds[0] != AutoDefectFix || kinds[1] != AutoDefectTest {
		t.Fatalf("defects = %v, want [fix test]", kinds)
	}
}

// A store with no settings watcher must still take a profile edit: the notify
// hook is optional, and a change with nobody to tell is not an error.
func TestEditWorkerProfilesWithoutNotifyDoesNotPanic(t *testing.T) {
	t.Parallel()
	s := openTestStore(t, func(d *StoreDeps) { d.SettingsNotify = nil })
	if err := s.EditWorkerProfiles("owner", func(profiles []protocol.WorkerProfile) ([]protocol.WorkerProfile, error) {
		return append(profiles, protocol.WorkerProfile{Name: "fast"}), nil
	}); err != nil {
		t.Fatalf("EditWorkerProfiles: %v", err)
	}
}

func TestSetModelScoreSourceByActor(t *testing.T) {
	for _, tc := range []struct{ actor, source string }{
		{"owner", "owner"}, {"cto", "cto"}, {protocol.CTOOwnerWordsActor, "cto"},
	} {
		t.Run(tc.actor, func(t *testing.T) {
			s := openTestStore(t, nil)
			score := 54.0
			if _, err := s.SetModelScore("pi/m", "", &score, tc.actor); err != nil {
				t.Fatal(err)
			}
			stored, err := s.Scores()
			if err != nil || len(stored) != 1 {
				t.Fatalf("scores = %+v, %v", stored, err)
			}
			if stored[0].Source != tc.source {
				t.Errorf("source = %q, want %q", stored[0].Source, tc.source)
			}
		})
	}
}
