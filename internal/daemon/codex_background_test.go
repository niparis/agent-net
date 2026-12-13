package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The server unloads an idle thread if its resume client disconnected. A busy
// turn can keep running after that disconnect, as in the reported failure.
type idleUnloadingCodex struct {
	d                  *Daemon
	subscribed, loaded bool
	resumes            int
	archived           bool
	operations         []string
}

func (f *idleUnloadingCodex) call(_ context.Context, method string, params any) (json.RawMessage, error) {
	f.operations = append(f.operations, method)
	if method == "thread/unarchive" {
		p, ok := params.(map[string]any)
		if !ok || p["threadId"] != "saved-thread" {
			return nil, fmt.Errorf("unknown archived thread: %v", params)
		}
		f.archived = false
		return json.RawMessage(`{"thread":{"id":"saved-thread"}}`), nil
	}
	if method != "thread/resume" {
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	if f.archived {
		return nil, fmt.Errorf("session saved-thread is archived. Run codex unarchive first")
	}
	f.resumes++
	f.subscribed, f.loaded = true, true
	f.d.sessions[key("codex", "saved-thread")] = &localSession{sessionID: "test-session", info: protocol.SessionInfo{Harness: "codex", NativeID: "saved-thread"}}
	return json.RawMessage(`{"thread":{"id":"saved-thread"}}`), nil
}
func (f *idleUnloadingCodex) close() { f.subscribed = false }
func (f *idleUnloadingCodex) completeTurn() {
	if !f.subscribed {
		f.loaded = false
	}
}
func (f *idleUnloadingCodex) message() error {
	if !f.loaded {
		return fmt.Errorf("thread unloaded and its MCP child exited")
	}
	return nil
}

func isolateCodexTest(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	for key, path := range map[string]string{
		"HOME": "home", "AGENT_NET_CONFIG_DIR": "config", "AGENT_NET_STATE_DIR": "state",
		"AGENT_NET_SOCKET": "agent-net.sock", "AGENT_NET_GATEWAY_DATA": "gateway", "AGENT_NET_CLAUDE_SESSIONS_DIR": "claude-sessions",
	} {
		t.Setenv(key, filepath.Join(root, path))
	}
}

func backgroundCodexFixture(t *testing.T) (*Daemon, *idleUnloadingCodex) {
	t.Helper()
	isolateCodexTest(t)
	d, _, _ := newStateCleanupDaemon(t)
	d.sessions = make(map[string]*localSession)
	d.cfg.testGatewayCall = func(context.Context, string, any) (json.RawMessage, bool, error) {
		return json.RawMessage(`{}`), true, nil
	}
	f := &idleUnloadingCodex{d: d}
	t.Cleanup(d.closeOwnerCodex)
	return d, f
}

func resumedBackgroundCodexFixture(t *testing.T) (*Daemon, *idleUnloadingCodex) {
	t.Helper()
	d, f := backgroundCodexFixture(t)
	if _, err := d.prepareOwnerCodexOn(context.Background(), protocol.StartedSession{Harness: "codex", NativeID: "saved-thread", Path: t.TempDir()}, true, f); err != nil {
		t.Fatal(err)
	}
	return d, f
}

func TestCodexBackgroundResumeReachableAfterTurn(t *testing.T) {
	_, f := resumedBackgroundCodexFixture(t)
	f.completeTurn()
	if err := f.message(); err != nil {
		t.Fatal(err)
	}
	if f.resumes != 1 {
		t.Fatalf("resumes = %d, want one", f.resumes)
	}
}

func TestCodexBackgroundOwnerStopDoesNotResume(t *testing.T) {
	d, f := resumedBackgroundCodexFixture(t)
	if _, err := d.sessionStopLocal(context.Background(), "test-session"); err != nil {
		t.Fatal(err)
	}
	f.completeTurn()
	if f.loaded || f.subscribed {
		t.Fatal("owner-stopped thread still retained")
	}
	if f.resumes != 1 {
		t.Fatalf("owner stop resumed thread: %d resumes", f.resumes)
	}
}

func TestCodexRetentionLeavesWorkersAlone(t *testing.T) {
	d, f := backgroundCodexFixture(t)
	f.subscribed, f.loaded = true, true
	d.sessions[key("codex", "worker-thread")] = &localSession{sessionID: "worker-session", info: protocol.SessionInfo{Harness: "codex", NativeID: "worker-thread", Worker: &protocol.WorkerInfo{}}}
	if _, err := d.sessionStopLocal(context.Background(), "worker-session"); err == nil {
		t.Fatal("owner stop accepted worker")
	}
	if !f.subscribed || !f.loaded || f.resumes != 0 {
		t.Fatal("owner stop changed worker lifetime")
	}
	if len(d.ownerCodex) != 0 {
		t.Fatal("worker acquired an owner subscription")
	}
}

func TestCodexStoppedConversationResumes(t *testing.T) {
	d, f := backgroundCodexFixture(t)
	f.archived = true
	r, err := d.prepareOwnerCodexOn(context.Background(), protocol.StartedSession{Harness: "codex", NativeID: "saved-thread", Path: t.TempDir()}, true, f)
	if err != nil {
		t.Fatal(err)
	}
	if r.NativeID != "saved-thread" || !f.subscribed || f.archived {
		t.Fatal("resume did not restore the same stopped conversation")
	}
	want := []string{"thread/resume", "thread/unarchive", "thread/resume"}
	if fmt.Sprint(f.operations) != fmt.Sprint(want) {
		t.Fatalf("operations %v, want %v", f.operations, want)
	}
}
