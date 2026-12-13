package daemon

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestContinuedHandbackRecordsUnrecordedHeadAndPushes(t *testing.T) {
	w, repo, wt := leftoverWorker(t)
	withOrigin(t, repo)
	d, f := handbackRecordDaemon(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
	})
	// The first worker finished its commit but could not finish the task.
	notice := handBack(t, d, w, protocol.WorkerHandbackRequest{Status: protocol.StatusBlocked, Report: "blocked"})
	t.Logf("build: %s\nstep: hand back blocked\n%s", gitHead(t, ".", "HEAD"), notice)
	if len(f.frames(protocol.FrameChangeSubmit)) != 0 {
		t.Fatal("blocked work was recorded")
	}
	head := gitHead(t, wt, "HEAD")
	// A continue starts at that head and only hands back the finished work.
	w.base, w.sessionID = head, "s_continue"
	id, problem := d.recordHandbackChange(context.Background(), w, nil)
	if id == "" || problem != "" {
		t.Fatalf("id=%q problem=%q", id, problem)
	}
	q := submitted(t, f)
	t.Logf("step: continue and hand back done without a commit\nchange: %s\nhead: %s\nerrors: %q", id, q.HeadCommit, problem)
	if q.HeadCommit != head || q.BaseCommit != gitHead(t, repo, "main") {
		t.Fatalf("recorded %+v", q)
	}
	if got := gitRemoteHead(t, repo, w.branch); got != head {
		t.Fatalf("remote head %s, want %s", got, head)
	}
}

func TestContinuedHandbackSkipsRecordedHead(t *testing.T) {
	w, _, wt := leftoverWorker(t)
	d, f := handbackRecordDaemon(t)
	w.base = gitHead(t, wt, "HEAD")
	f.answer(protocol.FrameChangeList, func(json.RawMessage) (any, error) {
		return protocol.ChangeListResult{Changes: []protocol.ChangeView{{Change: protocol.Change{ID: "ch_recorded", Project: w.project, Caller: w.owner, HeadCommit: w.base}}}}, nil
	})
	id, problem := d.recordHandbackChange(context.Background(), w, nil)
	if id != "" || problem != "" || len(f.frames(protocol.FrameChangeSubmit)) != 0 {
		t.Fatalf("id=%q problem=%q", id, problem)
	}
	if len(f.frames(protocol.FrameDeliveryNeedsPush)) != 0 {
		t.Fatal("unchanged work was pushed again")
	}
}
