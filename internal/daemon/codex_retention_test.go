package daemon

import "testing"

type retainedCodexFake struct{ closed bool }

func (f *retainedCodexFake) close() { f.closed = true }

func TestCodexBackgroundSubscriptionSurvivesIdle(t *testing.T) {
	d := &Daemon{}
	f := &retainedCodexFake{}
	d.retainOwnerCodex("saved-thread", f)
	if f.closed {
		t.Fatal("idle background thread lost its subscriber")
	}
	if !d.releaseOwnerCodex("saved-thread") || !f.closed {
		t.Fatal("owner stop did not release subscription")
	}
	if d.releaseOwnerCodex("saved-thread") {
		t.Fatal("stopped thread was retained again")
	}
}

func TestCodexRetentionLeavesWorkersAlone(t *testing.T) {
	d := &Daemon{}
	if d.releaseOwnerCodex("worker-thread") {
		t.Fatal("worker acquired an owner subscription")
	}
}

func TestCodexRetentionShutdown(t *testing.T) {
	d := &Daemon{}
	f := &retainedCodexFake{}
	d.retainOwnerCodex("saved-thread", f)
	d.closeOwnerCodex()
	if !f.closed {
		t.Fatal("daemon shutdown leaked subscription")
	}
	next := &retainedCodexFake{}
	d.retainOwnerCodex("late-thread", next)
	if !next.closed {
		t.Fatal("shutdown accepted subscription")
	}
}
