package daemon

import (
	"context"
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

// Both CTO entry points stop a shared Codex thread the same way: through Codex's
// archive, even when the thread is no longer in the discovery table. Before the
// fix, session_change refused with "cannot tell which program runs this codex
// session", and cto_op archived only while the table still had the row.
func TestCTOStopArchivesSharedCodexThreadThroughBothEntries(t *testing.T) {
	stops := map[string]func(t *testing.T, n *node, sid string) (any, error){
		"session_change": func(t *testing.T, n *node, sid string) (any, error) {
			return ctoControl(n, "stop", sid)
		},
		"cto_op": func(t *testing.T, n *node, sid string) (any, error) {
			words := "stop the codex thread"
			ctoOwnerSays(t, n.d, words)
			args, _ := json.Marshal(map[string]any{"method": "session_stop", "args": map[string]any{"session_id": sid}, "owner_words": words})
			return n.d.runCTOToolRaw(context.Background(), "cto_op", args)
		},
	}
	for entry, stop := range stops {
		t.Run(entry, func(t *testing.T) {
			n, f, sid := sharedCodexStopFixture(t, "idle")
			forgetCodexThreadRow(t, n, "stop-thread")
			dropOwnerCodexSubscription(n, "stop-thread")
			got, err := stop(t, n, sid)
			if err != nil {
				t.Fatalf("%s stop of a shared Codex thread: %v", entry, err)
			}
			raw, _ := json.Marshal(got)
			if !strings.Contains(string(raw), "archived in Codex") {
				t.Fatalf("%s stop did not say the conversation is archived: %s", entry, raw)
			}
			f.mu.Lock()
			kept := f.archived["stop-thread"]
			f.mu.Unlock()
			if kept == nil || f.has("stop-thread") {
				t.Fatalf("%s stop did not archive the thread", entry)
			}
			if !f.has("other-thread") {
				t.Fatalf("%s stop ended the other thread", entry)
			}
		})
	}
}
