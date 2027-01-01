package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestDeliveryReconcile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind                       string
		old, report, wrongMachine, stale bool
		want                             string
	}{
		{name: "external", kind: "external", want: protocol.ChangeDone},
		{name: "abandoned", kind: "abandoned", old: true, want: protocol.ChangeStopped},
		{name: "young", kind: "abandoned", want: protocol.ChangeOpen},
		{name: "reported", kind: "abandoned", old: true, report: true, want: protocol.ChangeOpen},
		{name: "wrong machine", kind: "external", wrongMachine: true, want: protocol.ChangeOpen},
		{name: "stale revision", kind: "external", stale: true, want: protocol.ChangeOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeliveryRig(t)
			c := r.submit(r.a, r.workerSubmit("feat/test", commitA)).Change.Change
			if tc.old {
				if _, err := r.s.db.Exec(`UPDATE delivery_changes SET created_at=? WHERE id=?`, r.s.now().Add(-8*24*time.Hour).Unix(), c.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.report {
				r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: c.ID, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
			}
			machine := r.a
			if tc.wrongMachine {
				machine = r.b
			}
			q := protocol.ChangeReconcileRequest{ChangeID: c.ID, Revision: c.Revision, HeadCommit: c.HeadCommit, Kind: tc.kind, MergedCommit: commitMerged}
			if tc.stale {
				q.Revision++
			}
			_, err := deliveryCall[protocol.ChangeView](r, machine, protocol.FrameChangeReconcile, q)
			if tc.want != protocol.ChangeOpen && err != nil {
				t.Fatal(err)
			}
			v, err := r.s.GetChange(c.ID)
			if err != nil {
				t.Fatal(err)
			}
			if v.Change.State != tc.want {
				t.Fatalf("state %s, want %s", v.Change.State, tc.want)
			}
			if tc.want == protocol.ChangeDone && (len(v.Evidence) != 1 || v.Evidence[0].Fields["merge_kind"] != "external" || v.Change.MergedCommit != commitMerged) {
				t.Fatalf("missing external merge record: %+v", v)
			}
		})
	}
}

func TestDeliveryReconcileListKeepsTerminalEvidence(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feat/test", commitA)).Change.Change
	_, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, protocol.ChangeReconcileRequest{ChangeID: c.ID, Revision: c.Revision, HeadCommit: c.HeadCommit, Kind: "external", MergedCommit: commitMerged})
	if err != nil {
		t.Fatal(err)
	}
	page, err := r.s.ListChanges(protocol.ChangeListRequest{State: protocol.ChangeDone})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 1 || len(page.Changes[0].Evidence) != 1 || page.Changes[0].Evidence[0].Note != "merged outside agent-net" {
		t.Fatalf("missing list status: %+v", page)
	}
	var pending int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM delivery_step_tasks WHERE change_id=?`, c.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("%d pending tasks after external merge", pending)
	}
}

func TestDeliveryReconcileHeadEqualsBaseStaysOpen(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	q := r.workerSubmit("feat/empty", commitA)
	q.BaseCommit = commitA
	c := r.submit(r.a, q).Change.Change
	_, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, protocol.ChangeReconcileRequest{ChangeID: c.ID, Revision: c.Revision, HeadCommit: c.HeadCommit, Kind: "external", MergedCommit: commitMerged})
	if err == nil {
		t.Fatal("external merge accepted for head equal to base")
	}
	v, err := r.s.GetChange(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Change.State != protocol.ChangeOpen || len(v.Evidence) != 0 {
		t.Fatalf("empty change was reconciled: %+v", v)
	}
}

// passedToMerge records the caller's accept and the merger's test on commitA,
// so the merger's merge report is the next thing the change needs.
func passedToMerge(t *testing.T, r *deliveryRig, c protocol.Change) {
	t.Helper()
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: c.ID, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.sonnet, ChangeID: c.ID, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: commitA,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull}})
}

// mergeReport is the merger's merge pass: it fast-forwarded main to commitMerged.
func mergeReport(c protocol.Change, session string) protocol.StepReportRequest {
	yes := true
	return protocol.StepReportRequest{SessionID: session, ChangeID: c.ID, StepRef: protocol.StepRef{Step: protocol.StepMerge}, Result: protocol.StepResultPass, Commit: commitA,
		Fields: map[string]string{protocol.FieldMergedCommit: commitMerged}, MergeContainsHead: &yes}
}

// externalReconcile is the daemon's observation that main now holds c's head.
func externalReconcile(c protocol.Change) protocol.ChangeReconcileRequest {
	return protocol.ChangeReconcileRequest{ChangeID: c.ID, Revision: c.Revision, HeadCommit: c.HeadCommit, Kind: "external", MergedCommit: commitMerged}
}

func stepClosedNotices(t *testing.T, r *deliveryRig, session string) int {
	t.Helper()
	var n int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE recipient=? AND body LIKE '[agent-net step closed]%'`, session).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func latestMergeEvidence(t *testing.T, r *deliveryRig, change string) protocol.Evidence {
	t.Helper()
	evidence, err := changeEvidence(r.s.db, change)
	if err != nil {
		t.Fatal(err)
	}
	var out *protocol.Evidence
	for i := range evidence {
		if evidence[i].StepRef == (protocol.StepRef{Step: protocol.StepMerge}) {
			out = &evidence[i]
		}
	}
	if out == nil {
		t.Fatal("no merge evidence")
	}
	return *out
}

// recordOldExternalMerge writes the external merge the daemon recorded before
// the grace window existed: merge evidence at time at, the change done, and no
// after-merge tasks.
func recordOldExternalMerge(t *testing.T, r *deliveryRig, c protocol.Change, at int64) {
	t.Helper()
	tx, err := r.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	e := protocol.Evidence{ChangeID: c.ID, Revision: c.Revision, StepRef: protocol.StepRef{Step: protocol.StepMerge}, Result: protocol.StepResultPass, Commit: c.HeadCommit,
		By: "daemon", At: at, Note: "merged outside agent-net",
		Fields: map[string]string{"reconcile_kind": "external", "merge_kind": "external", protocol.FieldMergedCommit: commitMerged}}
	if err := insertEvidence(tx, e); err != nil {
		t.Fatal(err)
	}
	c.State, c.MergedCommit = protocol.ChangeDone, commitMerged
	if err := writeChange(tx, c, false); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM delivery_step_tasks WHERE change_id=? AND after_merge=1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The race seen live on 2026-11-08 (change ch_d176): the merger passed its
// test and fast-forwarded main, and the daemon's git check saw the merge
// seconds before the merger's own report. The daemon must not record the merge
// yet, and the merger's report must then be accepted.
func TestDeliveryReconcileWaitsForMergerReport(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/race", commitA)).Change.Change
	passedToMerge(t, r, c)

	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalReconcile(c)); err == nil {
		t.Fatal("external merge recorded seconds after the merger's test report")
	}
	if v := r.get(c.ID); v.Change.State != protocol.ChangeOpen || len(v.Evidence) != 2 {
		t.Fatalf("change moved during the grace window: %+v", v)
	}

	res := r.mustReport(r.a, mergeReport(c, r.sonnet))
	if res.Change.Change.State != protocol.ChangeMerged || res.Change.Change.MergedCommit != commitMerged {
		t.Fatalf("merger's merge report left the change %+v", res.Change.Change)
	}
}

// After the grace window the daemon records the merge from git. The change is
// done and queues no steps. The merger still reports the merge: its report for
// the same merged commit is accepted, it becomes the latest merge report in
// place of the git observation, and the merger is not told the change was closed.
func TestDeliveryMergerConfirmsExternalMerge(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/confirm", commitA)).Change.Change
	passedToMerge(t, r, c)
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: r.sonnet, ChangeID: c.ID, StepRef: protocol.StepRef{Step: protocol.StepMerge}, Commit: commitA}); err != nil {
		t.Fatalf("claim merge: %v", err)
	}
	r.clk.advance(11 * time.Minute)
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalReconcile(c)); err != nil {
		t.Fatalf("external merge after the grace window: %v", err)
	}
	if got := r.get(c.ID).Change.State; got != protocol.ChangeDone {
		t.Fatalf("state %s after a plain external merge, want done", got)
	}
	if n := stepClosedNotices(t, r, r.sonnet); n != 0 {
		t.Fatalf("merger got %d step closed notices for an external merge", n)
	}

	res := r.mustReport(r.a, mergeReport(c, r.sonnet))
	if res.Change.Change.State != protocol.ChangeMerged {
		t.Fatalf("state %s after the merger's confirmation, want merged", res.Change.Change.State)
	}
	if latest := latestMergeEvidence(t, r, c.ID); latest.By != r.sonnet || latest.Fields["reconcile_kind"] != "" || latest.Fields[protocol.FieldMergedCommit] != commitMerged {
		t.Fatalf("latest merge evidence %+v, want the merger's report", latest)
	}
}

// A plain external merge is done and queues no steps. When the merger confirms
// that merge, the change moves to merged with its after-merge steps open, and it
// is done only once verify has passed.
func TestDeliveryMergerConfirmDoneOnlyAfterVerify(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/after", commitA)).Change.Change
	passedToMerge(t, r, c)
	r.clk.advance(11 * time.Minute)
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalReconcile(c)); err != nil {
		t.Fatal(err)
	}
	if got := r.get(c.ID).Change.State; got != protocol.ChangeDone {
		t.Fatalf("state %s after a plain external merge, want done", got)
	}
	r.mustReport(r.a, mergeReport(c, r.sonnet))
	if got := r.get(c.ID).Change.State; got != protocol.ChangeMerged {
		t.Fatalf("state %s after the merger's confirmation, want merged", got)
	}

	// The merger owns the test step, the caller owns release and verify.
	for _, ref := range []protocol.StepRef{ciTestRef, releaseRef, verifyRef} {
		session := r.caller
		fields := map[string]string{}
		if ref == ciTestRef {
			session = r.sonnet
			fields[protocol.FieldSuite] = protocol.SuiteFull
		}
		if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: session, ChangeID: c.ID, StepRef: ref, Commit: commitMerged}); err != nil {
			t.Fatalf("claim %s: %v", ref, err)
		}
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: session, ChangeID: c.ID, StepRef: ref, Result: protocol.StepResultPass, Commit: commitMerged, Fields: fields})
		want := protocol.ChangeMerged
		if ref == verifyRef {
			want = protocol.ChangeDone
		}
		if got := r.get(c.ID).Change.State; got != want {
			t.Fatalf("state %s after %s passed, want %s", got, ref, want)
		}
	}
}

// Before the grace window, the daemon recorded an external merge seconds after
// a merger's test report (change ch_d176 on 2026-11-08). Starting the gateway
// reopens that change: merged, with its after-merge steps queued. A plain
// external merge, with no test or merge report near it, stays done and queues
// no steps. Evidence is kept in both cases.
func TestDeliveryRepairExternalDone(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	raced := r.submit(r.a, r.workerSubmit("feature/raced", commitA)).Change.Change
	passedToMerge(t, r, raced)
	recordOldExternalMerge(t, r, raced, r.clk.now().Add(7*time.Second).Unix())
	before := r.get(raced.ID).Evidence

	plain := r.submit(r.a, r.workerSubmit("feature/plain", commitB)).Change.Change
	r.clk.advance(time.Hour)
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, protocol.ChangeReconcileRequest{ChangeID: plain.ID, Revision: plain.Revision, HeadCommit: plain.HeadCommit, Kind: "external", MergedCommit: commitMerged}); err != nil {
		t.Fatal(err)
	}
	if got := r.get(plain.ID).Change.State; got != protocol.ChangeDone {
		t.Fatalf("plain external merge is %s, want done", got)
	}

	if err := r.s.repairExternalDone(); err != nil {
		t.Fatal(err)
	}
	v := r.get(raced.ID)
	if v.Change.State != protocol.ChangeMerged {
		t.Fatalf("raced change is %s after repair, want merged", v.Change.State)
	}
	if len(v.Evidence) != len(before) {
		t.Fatalf("repair changed evidence: %d reports, had %d", len(v.Evidence), len(before))
	}
	var queued int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM delivery_step_tasks WHERE change_id=? AND after_merge=1`, raced.ID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued == 0 {
		t.Fatal("repair queued no after-merge step for the raced change")
	}

	if got := r.get(plain.ID).Change.State; got != protocol.ChangeDone {
		t.Fatalf("plain external merge moved to %s on repair, want done", got)
	}
	var plainTasks int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM delivery_step_tasks WHERE change_id=? AND after_merge=1`, plain.ID).Scan(&plainTasks); err != nil {
		t.Fatal(err)
	}
	if plainTasks != 0 {
		t.Fatalf("plain external merge has %d after-merge tasks, want none", plainTasks)
	}
}

// externalPRReconcile is the daemon's observation that a GitHub PR merged c's
// branch. The PR head is c's exact head; the merge commit is on main.
func externalPRReconcile(c protocol.Change, checks bool) protocol.ChangeReconcileRequest {
	return protocol.ChangeReconcileRequest{ChangeID: c.ID, Revision: c.Revision, HeadCommit: c.HeadCommit, Kind: "external",
		MergedCommit: commitMerged, PRNumber: 101, PRURL: "https://github.com/example/demo/pull/101", PRChecksPassed: checks}
}

func stepStatus(t *testing.T, v protocol.ChangeView, ref protocol.StepRef) protocol.StepStatus {
	t.Helper()
	for _, st := range v.Steps {
		if st.StepRef == ref {
			return st
		}
	}
	t.Fatalf("change has no step %s: %+v", ref, v.Steps)
	return protocol.StepStatus{}
}

func TestDeliveryReconcileExternalPRRecordsAcceptAndTest(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/pr", commitA)).Change.Change
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalPRReconcile(c, true)); err != nil {
		t.Fatal(err)
	}
	v := r.get(c.ID)
	if v.Change.State != protocol.ChangeMerged || v.Change.MergedCommit != commitMerged {
		t.Fatalf("external PR merge left the change %+v", v.Change)
	}
	note := "merged on GitHub by PR #101 (https://github.com/example/demo/pull/101); the lead's review there"
	accept := stepStatus(t, v, protocol.StepRef{Step: protocol.StepAccept})
	if accept.State != protocol.StepStatePassed || accept.Evidence == nil || accept.Evidence.Note != note {
		t.Fatalf("accept after external PR merge: %+v", accept)
	}
	test := stepStatus(t, v, protocol.StepRef{Step: protocol.StepTest})
	if test.State != protocol.StepStatePassed || test.Evidence == nil || test.Evidence.Note != note {
		t.Fatalf("test after external PR merge with passing checks: %+v", test)
	}
	merge := stepStatus(t, v, protocol.StepRef{Step: protocol.StepMerge})
	if merge.State != protocol.StepStatePassed || merge.Evidence == nil || merge.Evidence.Fields[protocol.FieldMergedCommit] != commitMerged {
		t.Fatalf("merge after external PR merge: %+v", merge)
	}
	// Verify runs after merge and stays for the caller.
	verify := stepStatus(t, v, protocol.StepRef{Step: protocol.StepVerify, AfterMerge: true})
	if verify.State == protocol.StepStatePassed {
		t.Fatalf("external PR merge passed verify: %+v", verify)
	}
	foundVerify := false
	for _, ref := range v.Next {
		if ref == (protocol.StepRef{Step: protocol.StepVerify, AfterMerge: true}) {
			foundVerify = true
		}
	}
	if foundVerify {
		t.Fatal("verify is next before its after-merge requirements passed")
	}
}

func TestDeliveryReconcileExternalPRWithoutChecksLeavesTestOpen(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/nochecks", commitA)).Change.Change
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalPRReconcile(c, false)); err != nil {
		t.Fatal(err)
	}
	v := r.get(c.ID)
	if v.Change.State != protocol.ChangeMerged {
		t.Fatalf("state %s, want merged", v.Change.State)
	}
	if accept := stepStatus(t, v, protocol.StepRef{Step: protocol.StepAccept}); accept.State != protocol.StepStatePassed {
		t.Fatalf("accept after external PR merge: %+v", accept)
	}
	test := stepStatus(t, v, protocol.StepRef{Step: protocol.StepTest})
	if test.State == protocol.StepStatePassed || test.Evidence != nil {
		t.Fatalf("test passed without checks: %+v", test)
	}
	// No test evidence was invented for the change.
	evidence, err := changeEvidence(r.s.db, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evidence {
		if e.StepRef == (protocol.StepRef{Step: protocol.StepTest}) {
			t.Fatalf("test evidence without passing checks: %+v", e)
		}
	}
}

func noWorkReconcile(c protocol.Change) protocol.ChangeReconcileRequest {
	return protocol.ChangeReconcileRequest{ChangeID: c.ID, Revision: c.Revision, HeadCommit: c.HeadCommit, Kind: protocol.ReconcileNoWork}
}

func noWorkNotices(t *testing.T, r *deliveryRig, session string) []string {
	t.Helper()
	rows, err := r.s.db.Query(`SELECT body FROM messages WHERE recipient=? AND body LIKE '[agent-net no work recorded]%'`, session)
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
	return bodies
}

// A change whose head equals its base is not merged and not closed. Its
// caller hears once per revision that no work was recorded, however often the
// daemon repeats the observation.
func TestDeliveryReconcileNoWorkTellsCallerOnce(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	q := r.workerSubmit("feat/empty", commitA)
	q.BaseCommit = commitA
	c := r.submit(r.a, q).Change.Change
	for i := 0; i < 3; i++ {
		if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, noWorkReconcile(c)); err != nil {
			t.Fatal(err)
		}
	}
	notices := noWorkNotices(t, r, c.Caller)
	if len(notices) != 1 || !strings.Contains(notices[0], c.ID) || !strings.Contains(notices[0], "Close it") || !strings.Contains(notices[0], "resubmit it") {
		t.Fatalf("caller notices: %q", notices)
	}
	v := r.get(c.ID)
	if v.Change.State != protocol.ChangeOpen || len(v.Evidence) != 0 || v.Change.MergedCommit != "" {
		t.Fatalf("no-work change was changed: %+v", v)
	}
}

// The notice is only for a change that records no commits beyond its base.
func TestDeliveryReconcileNoWorkNeedsHeadEqualBase(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feat/real", commitA)).Change.Change
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, noWorkReconcile(c)); err == nil {
		t.Fatal("no_work accepted for a change with commits beyond its base")
	}
	if notices := noWorkNotices(t, r, c.Caller); len(notices) != 0 {
		t.Fatalf("caller told about a change with work: %q", notices)
	}
}

// The merge record names the proof and the steps agent-net did not run, so
// agent_changes_find shows that no accept or review was faked.
func TestDeliveryReconcileExternalProofIsRecorded(t *testing.T) {
	t.Parallel()
	for _, proof := range []string{protocol.MergeProofAncestor, protocol.MergeProofCherry, protocol.MergeProofSquash} {
		t.Run(proof, func(t *testing.T) {
			r := newDeliveryRig(t)
			c := r.submit(r.a, r.workerSubmit("feat/"+proof, commitA)).Change.Change
			q := externalReconcile(c)
			q.Proof = proof
			if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, q); err != nil {
				t.Fatal(err)
			}
			v := r.get(c.ID)
			e := latestMergeEvidence(t, r, c.ID)
			if !strings.HasPrefix(e.Note, "merged outside agent-net: ") || e.Fields["merge_proof"] != proof || e.Fields["skipped_steps"] != "accept,test" {
				t.Fatalf("merge evidence does not name the proof: %+v", e)
			}
			for _, ref := range []protocol.StepRef{{Step: protocol.StepAccept}, {Step: protocol.StepTest}} {
				if st := stepStatus(t, v, ref); st.State == protocol.StepStatePassed || st.Evidence != nil {
					t.Fatalf("%s was recorded as run: %+v", ref, st)
				}
			}
		})
	}
}

// The caller accepted the change, then git showed its head on the default
// branch. The change is done. Its steps with no evidence are skipped with the
// reason, and none reads as ready or waiting: nobody can report them. Checked on
// the change view and on the list row agents read.
func TestExternalMergeAfterAcceptLeavesNoOpenStep(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/accepted", commitA)).Change.Change
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: c.ID, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	q := externalReconcile(c)
	q.Proof = protocol.MergeProofAncestor
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, q); err != nil {
		t.Fatal(err)
	}

	want := map[protocol.StepRef]string{
		{Step: protocol.StepAccept}:                    protocol.StepStatePassed,
		{Step: protocol.StepReview}:                    protocol.StepStateSkipped,
		{Step: protocol.StepTest}:                      protocol.StepStateSkipped,
		{Step: protocol.StepMerge}:                     protocol.StepStatePassed,
		{Step: protocol.StepTest, AfterMerge: true}:    protocol.StepStateSkipped,
		{Step: protocol.StepRelease, AfterMerge: true}: protocol.StepStateSkipped,
		{Step: protocol.StepVerify, AfterMerge: true}:  protocol.StepStateSkipped,
	}
	checkDoneSteps := func(name string, v protocol.ChangeView) {
		t.Helper()
		if v.Change.State != protocol.ChangeDone {
			t.Fatalf("%s: state %s, want done", name, v.Change.State)
		}
		if len(v.Steps) != len(want) {
			t.Fatalf("%s: %d steps, want %d", name, len(v.Steps), len(want))
		}
		for _, st := range v.Steps {
			if st.State != want[st.StepRef] {
				t.Errorf("%s: %s is %s, want %s (note %q)", name, st.StepRef, st.State, want[st.StepRef], st.Note)
			}
			if st.State == protocol.StepStateSkipped && st.Owner.Kind != protocol.OwnerNone && st.Note != "not run: the change is done" {
				t.Errorf("%s: %s skipped with note %q", name, st.StepRef, st.Note)
			}
		}
		if len(v.Next) != 0 {
			t.Errorf("%s: next steps %v on a done change", name, v.Next)
		}
	}
	checkDoneSteps("change", r.get(c.ID))

	page := r.list(protocol.ChangeListRequest{State: protocol.ChangeDone})
	if len(page.Changes) != 1 {
		t.Fatalf("done list has %d changes, want 1", len(page.Changes))
	}
	checkDoneSteps("list", page.Changes[0])
}

func TestDeliveryReconcileUnknownProofRejected(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feat/odd", commitA)).Change.Change
	q := externalReconcile(c)
	q.Proof = "trust me"
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, q); err == nil {
		t.Fatal("unknown proof accepted")
	}
}

func TestDeliveryReconcileExternalPRMergeNoteNamesPR(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/prnote", commitA)).Change.Change
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalPRReconcile(c, true)); err != nil {
		t.Fatal(err)
	}
	e := latestMergeEvidence(t, r, c.ID)
	if e.Note != "merged outside agent-net: PR #101 (https://github.com/example/demo/pull/101)" || e.Fields["merge_proof"] != "pr" {
		t.Fatalf("merge note: %+v", e)
	}
}

// The caller owns the change's steps, so it hears once that the change was
// recorded as merged outside agent-net.
func TestDeliveryReconcileExternalMergeTellsCaller(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	c := r.submit(r.a, r.workerSubmit("feature/told", commitA)).Change.Change
	if _, err := deliveryCall[protocol.ChangeView](r, r.a, protocol.FrameChangeReconcile, externalPRReconcile(c, true)); err != nil {
		t.Fatal(err)
	}
	// The after-merge step tasks for the caller are written by a dispatch pass
	// that runs after the reconcile. Force that pass here, so the step tasks
	// message exists before the notices are read.
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	// Match the notice by its own header. A step tasks message quotes the merge
	// note as evidence, so a phrase match would count it too.
	var bodies []string
	rows, err := r.s.db.Query(`SELECT body FROM messages WHERE recipient=? AND body LIKE '[agent-net merged outside]%' AND sender='agent-net'`, c.Caller)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, b)
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], c.ID) || !strings.Contains(bodies[0], "PR #101") || !strings.Contains(bodies[0], "I recorded it") {
		t.Fatalf("caller notices: %q", bodies)
	}
}
