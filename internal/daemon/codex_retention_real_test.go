package daemon

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestRealCodexRetentionAfterRestart(t *testing.T) {
	n, _, home, _, repo := realCodexFirstMessageNode(t)
	build, _ := exec.Command("git", "rev-parse", "HEAD").Output()
	t.Logf("build: %s", strings.TrimSpace(string(build)))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	r, err := n.d.sessionStart(ctx, protocol.SessionStartRequest{
		Project: repo, Harness: "codex", CTOProposal: true,
		FirstMessage: "Reply in one word.",
	})
	if err != nil || r.Status != "started" {
		t.Fatalf("start: %+v %v", r, err)
	}
	waitCodexRollout(t, home, r.NativeID, func(a []string, _ string) bool { return len(a) > 0 })
	t.Log("step open: own background thread loaded and online; errors: none")
	started := time.Now()
	n.restart()
	t.Logf("restart duration: %s", time.Since(started))
	// The control must be created after the adapter's loaded-list snapshot,
	// otherwise asynchronous recovery could retain the control as well.
	eventually(t, "Codex subscription restored by the adapter after restart", func() bool {
		n.d.ownerCodexMu.Lock()
		defer n.d.ownerCodexMu.Unlock()
		return n.d.ownerCodex[r.NativeID] != nil
	})
	observer, err := dialCodexSocket(ctx, codexSocketPath(home), "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.close()
	t.Log("step restart: daemon stopped and started on the same temporary state")
	// A control thread loses its only subscriber after the restart. Waiting for
	// its unload proves the server's idle timer fired, without a fixed pause.
	window, err := n.d.dialOwnerCodex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer window.close()
	raw, err := window.call(ctx, "thread/start", map[string]any{"cwd": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Thread.ID == "" {
		t.Fatalf("control thread: %s %v", raw, err)
	}
	control := out.Thread.ID
	_, err = window.call(ctx, "turn/start", map[string]any{"threadId": control, "input": []map[string]any{{"type": "text", "text": "Reply in one word.", "text_elements": []any{}}}})
	if err != nil {
		t.Fatal(err)
	}
	waitCodexRollout(t, home, control, func(a []string, _ string) bool { return len(a) > 0 })
	window.close()
	loaded := func(id string) bool {
		t.Helper()
		raw, err := observer.call(ctx, "thread/loaded/list", map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Data []string `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		for _, got := range out.Data {
			if got == id {
				return true
			}
		}
		return false
	}
	waitFor(t, "unsubscribed control thread unloaded", 3*time.Minute, func() bool { return !loaded(control) })
	t.Logf("step idle: control unloaded; background loaded=%v online=%v", loaded(r.NativeID), n.d.SessionID("codex", r.NativeID) != "")
	if !loaded(r.NativeID) {
		t.Fatal("background Codex thread unloaded after daemon restart")
	}
	if n.d.SessionID("codex", r.NativeID) == "" {
		t.Fatal("background Codex session offline after daemon restart")
	}
	t.Log("errors: none")
}
