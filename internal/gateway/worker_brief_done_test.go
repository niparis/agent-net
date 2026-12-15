package gateway

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The done list of the start is stored with the change, and the accept and
// review tasks check exactly that list, so grading equals the brief.
func TestWorkerBriefDoneReachesTheChangeAndStepTasks(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("acc", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetEdge(protocol.Edge{From: "acc", To: "demo", Kind: "accepts"}, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.UpsertSession(r.b, protocol.SessionInfo{Harness: "pi", NativeID: "acc", Repo: protocol.RepoInfo{Project: "acc"}}); err != nil {
		t.Fatal(err)
	}
	optInReview(t, r.s)
	done := []string{"the failing test passes", "no new warnings"}
	if err := r.s.trackWorkerStart("q_done", r.a, r.caller, "demo", "claude", "sandboxed", done); err != nil {
		t.Fatal(err)
	}
	if err := r.s.startSession(r.a, "q_done", r.worker); err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("agent-net/w_1", commitA)
	q.Difficulty = "hard"
	c := r.submit(r.a, q).Change.Change
	if !slices.Equal(c.Done, done) {
		t.Fatalf("change done = %#v, want %#v", c.Done, done)
	}
	if got := r.get(c.ID).Change.Done; !slices.Equal(got, done) {
		t.Fatalf("stored done = %#v, want %#v", got, done)
	}
	eventuallyWithin(t, 10*time.Second, "accept and review task notices", func() bool {
		var count int
		err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE body LIKE '%definition of done (check each):%'`).Scan(&count)
		return err == nil && count == 2
	})
	rows, err := r.s.db.Query(`SELECT body FROM messages WHERE body LIKE '%definition of done (check each):%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var bodies []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// One accept task and one review task, for their two owners.
	if len(bodies) != 2 {
		t.Fatalf("%d step tasks carry the done list, want 2: %#v", len(bodies), bodies)
	}
	for _, body := range bodies {
		for _, want := range done {
			if !strings.Contains(body, "- "+want) {
				t.Fatalf("step task lacks %q:\n%s", want, body)
			}
		}
	}
}

// A continue's own done list replaces the first one on the change, so the
// accept and review tasks of the new revision check the newest round only.
func TestContinueDoneListReplacesTheFirstOnTheChange(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("acc", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetEdge(protocol.Edge{From: "acc", To: "demo", Kind: "accepts"}, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.UpsertSession(r.b, protocol.SessionInfo{Harness: "pi", NativeID: "acc", Repo: protocol.RepoInfo{Project: "acc"}}); err != nil {
		t.Fatal(err)
	}
	first, second := []string{"first round outcome"}, []string{"second round outcome"}
	if err := r.s.trackWorkerStart("q_one", r.a, r.caller, "demo", "claude", "sandboxed", first); err != nil {
		t.Fatal(err)
	}
	if err := r.s.startSession(r.a, "q_one", r.worker); err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("agent-net/w_1", commitA)
	q.Difficulty = "hard"
	c := r.submit(r.a, q).Change.Change
	eventuallyWithin(t, 10*time.Second, "task notice for the first round", func() bool {
		var body string
		err := r.s.db.QueryRow(`SELECT body FROM messages WHERE body LIKE '%definition of done (check each):%' ORDER BY rowid DESC LIMIT 1`).Scan(&body)
		return err == nil && strings.Contains(body, "- first round outcome")
	})

	next, err := r.s.UpsertSession(r.a, protocol.SessionInfo{Harness: "claude", NativeID: "worker2", Model: "claude-opus-5-5", Repo: protocol.RepoInfo{Root: "/code/demo", Project: "demo"},
		Worker: &protocol.WorkerInfo{ID: "w_3", Owner: r.caller}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.trackWorkerStart("q_two", r.a, r.caller, "demo", "claude", "sandboxed", second); err != nil {
		t.Fatal(err)
	}
	if err := r.s.startSession(r.a, "q_two", next); err != nil {
		t.Fatal(err)
	}
	q2 := r.workerSubmit("agent-net/w_1", commitB)
	q2.Difficulty = "hard"
	q2.Origin = protocol.ChangeOrigin{Kind: protocol.OriginWorker, WorkerID: "w_3", SessionID: next}
	if got := r.submit(r.a, q2).Change.Change; got.ID != c.ID {
		t.Fatalf("second round is change %s, want %s", got.ID, c.ID)
	}
	if got := r.get(c.ID).Change.Done; !slices.Equal(got, second) {
		t.Fatalf("change done = %#v, want %#v", got, second)
	}
	eventuallyWithin(t, 10*time.Second, "task notice for the second round", func() bool {
		var body string
		err := r.s.db.QueryRow(`SELECT body FROM messages WHERE body LIKE '%definition of done (check each):%' ORDER BY rowid DESC LIMIT 1`).Scan(&body)
		return err == nil && strings.Contains(body, "- second round outcome")
	})
	var latest string
	if err := r.s.db.QueryRow(`SELECT body FROM messages WHERE body LIKE '%definition of done (check each):%' ORDER BY rowid DESC LIMIT 1`).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(latest, "- second round outcome") || strings.Contains(latest, "first round outcome") {
		t.Fatalf("newest step task does not list only the second done list:\n%s", latest)
	}
}
