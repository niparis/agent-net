package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Wave 4A-2a: a hand-back names neither a risk score nor a sensitive path, so
// nothing the daemon sends can require a review beyond the change's difficulty.
func TestDeliveryHandbackOmitsRiskAndSensitivePath(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{}, nil
	})
	repo, wt := deliveryWorktree(t)
	if err := os.MkdirAll(filepath.Join(wt, "internal/gateway"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "internal/gateway/store.go"), []byte("sensitive\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", ".")
	gitIn(t, wt, "commit", "-qm", "sensitive")
	w := &worker{id: "w_plain", worktree: wt, branch: "feat/x", base: gitHead(t, repo, "main"), owner: "s_owner", sessionID: "s_worker", project: "demo", difficultyUsed: "normal"}
	id, problem := n.d.recordHandbackChange(context.Background(), w, nil)
	if id == "" || problem != "" {
		t.Fatalf("id=%q problem=%q", id, problem)
	}
	frames := f.frames(protocol.FrameChangeSubmit)
	if len(frames) != 1 {
		t.Fatalf("frames=%d", len(frames))
	}
	var q map[string]any
	if err := json.Unmarshal(frames[0], &q); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"risk", "sensitive_path"} {
		if _, ok := q[key]; ok {
			t.Fatalf("change.submit still carries %s: %s", key, frames[0])
		}
	}
}
