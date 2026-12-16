package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A plugin hello that the daemon refuses is logged with the process that said
// it. A worker's start that then times out names that refusal in its failure,
// so the cause is not only "the plugin is not installed".
func TestRefusedWorkerHelloIsLoggedAndNamedInStartFailure(t *testing.T) {
	// The fake plugin says hello as another session than the one the daemon
	// gave the worker, so the daemon refuses it and the worker never registers.
	t.Setenv("FAKE_OC_WRONG_SESSION", "1")
	// The fake auth commands are separate race-instrumented processes.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(3 * time.Second)
	w := startWorkerNodeWithDeadline(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	_, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "its hello was refused") || !strings.Contains(err.Error(), "a worker has one session") {
		t.Fatalf("start error %v, want the refused hello named", err)
	}
	raw, err := os.ReadFile(filepath.Join(repo, "fake-opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec fakeOCRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	refused := w.logs.lines("plugin hello refused: client=opencode", fmt.Sprintf("pid=%d ", rec.Pid))
	if len(refused) != 1 || !strings.Contains(refused[0], "a worker has one session") {
		t.Errorf("refusal lines: %q", refused)
	}
	if got := w.logs.lines("did not register session", "its last hello was refused"); len(got) != 1 {
		t.Errorf("timeout line: %q", got)
	}
}

// A plugin hello that the daemon answers without a session ID leaves the
// plugin without a session. The log gives the reason.
func TestPluginHelloWithoutSessionIDLogsItsReason(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	logs := &logBuf{}
	n := startNode(t, g, nodeOpts{exe: "/x/opencode", logger: log.New(logs, "", 0)})
	lc := dialLocal(t, n.sock)
	raw, err := lc.call("hello", map[string]any{"client": "opencode", "harness": "opencode", "native_id": "ses_judge", "cwd": "/work/agent-net-difficulty-7/repo"})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	var reply struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.SessionID != "" {
		t.Fatalf("reply %s, want no session ID", raw)
	}
	eventually(t, "the reason line", func() bool {
		return len(logs.lines("plugin hello answered without a session ID: client=opencode native_id=ses_judge", "difficulty judge folder")) == 1
	})
}

// A worker's session report that the gateway refuses is logged once, and a
// worker whose hello was answered without an ID names that refusal in its start
// failure.
func TestRefusedWorkerSessionReportIsLoggedAndNamedInStartFailure(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(3 * time.Second)
	w := startWorkerNodeWithDeadline(t, g, set, func(c *Config) {
		// Refuse only the worker's own session. The owner's session must still
		// register, or the node never gets ready.
		c.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			up, ok := params.(protocol.SessionUpsert)
			if typ != "session.upsert" || !ok || up.Session.Worker == nil {
				return nil, false, nil
			}
			return nil, true, errors.New("gateway refused the worker session: test")
		}
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	_, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "answered without a session ID") || !strings.Contains(err.Error(), "gateway refused the worker session: test") {
		t.Fatalf("start error %v, want the refused report named", err)
	}
	if got := w.logs.lines("session.upsert refused: harness=opencode", "worker=true", "gateway refused the worker session: test"); len(got) != 1 {
		t.Errorf("upsert refusal lines: %q", got)
	}
}
