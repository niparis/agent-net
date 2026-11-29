package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// roleSessionHarness starts a gateway and a Claude node with a temp HOME so
// roleSession tests exercise the real sessionStart path in isolation.
func roleSessionHarness(t *testing.T) (*testGateway, *claudeNode) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	n := chiefStartNode(t, g)
	return g, n
}

func TestRoleSessionStartsAndPinsFromSpec(t *testing.T) {
	g, n := roleSessionHarness(t)
	setChiefModels(t, g, "claude · anthropic · claude-opus-5-5")
	dir := filepath.Join(n.d.cfg.StateDir, "role-chief")
	var pinned string
	var starting atomic.Bool
	spec := roleSpec{
		Name:         protocol.RoleChief,
		MCPProfile:   toolcatalog.RoleAgent,
		Folder:       func() string { return dir },
		FirstMessage: "Role start prompt.",
		Starting:     &starting,
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{}, nil
		},
		Pin: func(_ context.Context, sessionID string) error {
			pinned = sessionID
			return nil
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	killRecordedClaude(t, dir)
	if pinned == "" {
		t.Fatal("expected started role session to be pinned")
	}
	rec := readClaude(t, dir)
	if argValue(rec.Args, "--model") != "claude-opus-5-5" || rec.Args[len(rec.Args)-1] != spec.FirstMessage {
		t.Fatalf("args = %v", rec.Args)
	}
}

func TestRoleSessionSkipsWhenOnline(t *testing.T) {
	_, n := roleSessionHarness(t)
	picked := false
	spec := roleSpec{
		Name: "ops",
		Folder: func() string {
			return filepath.Join(n.d.cfg.StateDir, "ops")
		},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{SessionID: "s_online", Online: true}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			picked = true
			return protocol.RolePickResult{}, errors.New("should not pick")
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if picked {
		t.Fatal("online role session should not trigger pick or start")
	}
}

func TestRoleSessionSkipsWhenCleared(t *testing.T) {
	_, n := roleSessionHarness(t)
	picked := false
	spec := roleSpec{
		Name: "ops",
		Folder: func() string {
			return filepath.Join(n.d.cfg.StateDir, "ops")
		},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{Cleared: true}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			picked = true
			return protocol.RolePickResult{}, errors.New("should not pick")
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if picked {
		t.Fatal("cleared role session should not trigger pick or start")
	}
}

func TestRoleSessionSkipsOfflineWakeableHarness(t *testing.T) {
	g, n := roleSessionHarness(t)
	session, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{
		Harness:  "codex",
		NativeID: "wakeable-role",
		Cwd:      "/w/role",
		Name:     "wakeable role",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.NodeID(), session); err != nil {
		t.Fatal(err)
	}
	picked := false
	spec := roleSpec{
		Name: "ops",
		Folder: func() string {
			return filepath.Join(n.d.cfg.StateDir, "ops")
		},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{SessionID: session, Online: false}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			picked = true
			return protocol.RolePickResult{}, errors.New("should not pick")
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if picked {
		t.Fatal("offline wakeable role session should be left to wake path")
	}
}

func TestRoleLoopFailureRetryBackoffAndGate(t *testing.T) {
	_, n := roleSessionHarness(t)
	var attempts int
	shouldRun := false
	failErr := errors.New("gateway unavailable")
	spec := roleSpec{
		Name:       "ops",
		RetryAfter: 10 * time.Minute,
		ShouldRun:  func() bool { return shouldRun },
		Status: func(context.Context) (roleStatus, error) {
			attempts++
			if failErr != nil {
				return roleStatus{}, failErr
			}
			return roleStatus{SessionID: "s_ok", Online: true}, nil
		},
	}
	var state roleLoopState
	t0 := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)

	// Gate false: nothing runs.
	state.step(context.Background(), n.d, spec, t0)
	if attempts != 0 {
		t.Fatalf("attempts = %d while ShouldRun is false, want 0", attempts)
	}

	// Gate true, first try fails and arms backoff.
	shouldRun = true
	state.step(context.Background(), n.d, spec, t0)
	if attempts != 1 || !state.failedAt.Equal(t0) {
		t.Fatalf("after first failure: attempts=%d failedAt=%v, want 1 and %v", attempts, state.failedAt, t0)
	}

	// Before RetryAfter elapses, loop skips without calling Status again.
	state.step(context.Background(), n.d, spec, t0.Add(9*time.Minute+59*time.Second))
	if attempts != 1 {
		t.Fatalf("attempts = %d during backoff, want 1", attempts)
	}

	// Once RetryAfter elapses, loop retries and clears failedAt on success.
	failErr = nil
	state.step(context.Background(), n.d, spec, t0.Add(10*time.Minute))
	if attempts != 2 || !state.failedAt.IsZero() {
		t.Fatalf("after retry success: attempts=%d failedAt=%v, want 2 and zero", attempts, state.failedAt)
	}
}

func TestRoleLoopStopsOnContextCancel(t *testing.T) {
	_, n := roleSessionHarness(t)
	ticked := make(chan struct{}, 1)
	spec := roleSpec{
		Name:      "ops",
		LoopEvery: 5 * time.Millisecond,
		Status: func(context.Context) (roleStatus, error) {
			select {
			case ticked <- struct{}{}:
			default:
			}
			return roleStatus{SessionID: "s_online", Online: true}, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.d.runRoleLoop(ctx, spec)
	}()
	select {
	case <-ticked:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("role loop did not tick")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("role loop did not stop after cancel")
	}
}

func TestRoleSessionCustomComposableRole(t *testing.T) {
	_, n := roleSessionHarness(t)
	dir := filepath.Join(n.d.cfg.StateDir, "custom-architect")
	var pinned string
	spec := roleSpec{
		Name:         "architect",
		MCPProfile:   toolcatalog.RoleCTO,
		Folder:       func() string { return dir },
		FirstMessage: "You are the custom architect role.",
		Skills:       []string{"agent-net-setup"},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			return protocol.RolePickResult{
				Harness: "claude",
				Model:   "claude-opus-5-5",
			}, nil
		},
		Pin: func(_ context.Context, sessionID string) error {
			pinned = sessionID
			return nil
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	killRecordedClaude(t, dir)
	if pinned == "" {
		t.Fatal("custom composable role was not pinned")
	}
	rec := readClaude(t, dir)
	if argValue(rec.Args, "--model") != "claude-opus-5-5" || rec.Args[len(rec.Args)-1] != spec.FirstMessage {
		t.Fatalf("custom role args = %v", rec.Args)
	}
	if _, ok := rec.Settings["autoMemoryEnabled"]; ok {
		t.Fatalf("custom role unexpectedly inherited chief-only settings: %v", rec.Settings)
	}
}
