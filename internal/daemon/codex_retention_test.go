package daemon

import "testing"

type retainedCodexFake struct{ closed bool }

func (f *retainedCodexFake) close() { f.closed = true }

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
