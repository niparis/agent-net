package gateway

import (
	"fmt"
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

// doneListChange submits a worker's change that carries done. The submit
// queues step tasks for its caller, which a test replaces with its own.
func doneListChange(t *testing.T, r *deliveryRig, branch string, done ...string) protocol.Change {
	t.Helper()
	quietDispatch(t, r)
	q := r.workerSubmit(branch, commitA)
	q.Done = done
	c := r.submit(r.a, q).Change.Change
	if _, err := r.s.db.Exec(`DELETE FROM delivery_step_tasks WHERE change_id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	return c
}

// quietDispatch takes every session offline. The submit wakes the dispatcher,
// which would otherwise hand out the step tasks a test queues itself.
func quietDispatch(t *testing.T, r *deliveryRig) {
	t.Helper()
	if _, err := r.s.db.Exec(`UPDATE sessions SET online=0`); err != nil {
		t.Fatal(err)
	}
}

// queueCallerTasks queues an unclaimed task for each step, owned by the
// caller as the dispatch finds them, and returns them for session.
func queueCallerTasks(t *testing.T, r *deliveryRig, c protocol.Change, session string, steps ...string) []nodeTaskTarget {
	t.Helper()
	var targets []nodeTaskTarget
	for _, step := range steps {
		if _, err := r.s.db.Exec(`INSERT INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,created_at) VALUES(?,1,?,'',0,'/caller',0)`, c.ID, step); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, nodeTaskTarget{id: c.ID, revision: 1, ref: protocol.StepRef{Step: step}, owner: "/caller", session: session})
	}
	return targets
}

// The caller that started the worker wrote the done list into the brief, so
// an accept task sent to that caller does not repeat it.
func TestCallerAcceptTaskOmitsDoneList(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := doneListChange(t, r, "feature/caller-accept", "the failing test passes")
	targets := queueCallerTasks(t, r, c, r.caller, "accept")
	m, err := r.s.storeStepTaskMessage(targets[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Body, "step: accept") {
		t.Fatalf("accept task lacks its step:\n%s", m.Body)
	}
	if strings.Contains(m.Body, "definition of done") || strings.Contains(m.Body, "the failing test passes") {
		t.Fatalf("accept task to its caller repeats the done list:\n%s", m.Body)
	}
}

// Batched accept tasks for two changes, both sent to their caller, carry no
// done list on the batch line either.
func TestCallerBatchedAcceptTasksOmitDoneLists(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	first := doneListChange(t, r, "feature/batch-one", "first change outcome")
	second := doneListChange(t, r, "feature/batch-two", "second change outcome")
	var targets []nodeTaskTarget
	targets = append(targets, queueCallerTasks(t, r, first, r.caller, "accept")...)
	targets = append(targets, queueCallerTasks(t, r, second, r.caller, "accept")...)
	m, err := r.s.storeStepTaskMessagesInternal(targets, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Body, first.ID) || !strings.Contains(m.Body, second.ID) {
		t.Fatalf("batch lacks one of its changes:\n%s", m.Body)
	}
	if strings.Contains(m.Body, "check each") || strings.Contains(m.Body, "change outcome") {
		t.Fatalf("batched accept tasks to their caller repeat a done list:\n%s", m.Body)
	}
}

// A review grades the outcomes the brief named, so it keeps the list. An accept
// sent to a session that did not write the brief, such as a lead, keeps it too.
func TestDoneListStaysOnReviewAndOnOtherSessionsAccept(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	cases := []struct {
		name, session, step string
	}{
		{"review to its reviewer", r.reviewer, "review"},
		{"review to the caller", r.caller, "review"},
		{"accept to a lead", r.sonnet, "accept"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := doneListChange(t, r, fmt.Sprintf("feature/keeps-list-%d", i), "the failing test passes")
			targets := queueCallerTasks(t, r, c, tc.session, tc.step)
			m, err := r.s.storeStepTaskMessage(targets[0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(m.Body, "definition of done (check each):\n- the failing test passes") {
				t.Fatalf("%s task lacks the done list:\n%s", tc.step, m.Body)
			}
		})
	}
}
