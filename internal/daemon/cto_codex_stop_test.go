package daemon

import (
	"encoding/json"
	"strings"
	"testing"
)

// forgetCodexThreadRow drops one thread from the adapter's discovery table
// while its local session stays. Discovery rebuilds that table on every refresh,
// so a thread can be missing from it while its session is still known.
func forgetCodexThreadRow(t *testing.T, n *node, thread string) {
	t.Helper()
	a := n.d.adapters["codex"].(*codexAdapter)
	a.mu.Lock()
	delete(a.threads, thread)
	a.mu.Unlock()
}

// dropOwnerCodexSubscription ends the daemon's own subscription to a thread, the
// one that keeps an owner's background thread loaded. Without it a stop has no
// release to fall back on.
func dropOwnerCodexSubscription(n *node, thread string) {
	n.d.ownerCodexMu.Lock()
	rpc := n.d.ownerCodex[thread]
	delete(n.d.ownerCodex, thread)
	n.d.ownerCodexMu.Unlock()
	if rpc != nil {
		rpc.close()
	}
}

// The CTO stops a shared Codex thread through session_change action stop, which
// uses Codex's archive even when the thread is no longer in the discovery table.
// Before the fix, the stop refused with "cannot tell which program runs this
// codex session".
func TestCTOStopArchivesSharedCodexThread(t *testing.T) {
	n, f, sid := sharedCodexStopFixture(t, "idle")
	forgetCodexThreadRow(t, n, "stop-thread")
	dropOwnerCodexSubscription(n, "stop-thread")
	got, err := ctoControl(n, "stop", sid)
	if err != nil {
		t.Fatalf("stop of a shared Codex thread: %v", err)
	}
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), "archived in Codex") {
		t.Fatalf("stop did not say the conversation is archived: %s", raw)
	}
	f.mu.Lock()
	kept := f.archived["stop-thread"]
	f.mu.Unlock()
	if kept == nil || f.has("stop-thread") {
		t.Fatal("stop did not archive the thread")
	}
	if !f.has("other-thread") {
		t.Fatal("stop ended the other thread")
	}
}
