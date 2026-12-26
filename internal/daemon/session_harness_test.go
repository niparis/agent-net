package daemon

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// recordingHarness has every optional capability and notes each call.
type recordingHarness struct{ calls []string }

func (h *recordingHarness) start(_ context.Context, _ *Daemon, in sessionStartInput) (protocol.StartedSession, error) {
	h.calls = append(h.calls, "start")
	return in.r, nil
}

func (h *recordingHarness) resume(_ context.Context, _ *Daemon, in sessionResumeInput) (protocol.StartedSession, error) {
	h.calls = append(h.calls, "resume")
	return in.r, nil
}

func (h *recordingHarness) prepareStart(context.Context, *Daemon, sessionStartPrepInput) (sessionStartPrepResult, error) {
	h.calls = append(h.calls, "prepareStart")
	return sessionStartPrepResult{background: true}, nil
}

func (h *recordingHarness) attachIfLive(context.Context, *Daemon, protocol.AgentView) (protocol.StartedSession, bool, error) {
	h.calls = append(h.calls, "attachIfLive")
	return protocol.StartedSession{}, false, nil
}

func (h *recordingHarness) beforeAttachLive(context.Context, *Daemon, protocol.AgentView, *localSession) error {
	h.calls = append(h.calls, "beforeAttachLive")
	return nil
}

func (h *recordingHarness) wake(context.Context, *Daemon, protocol.AgentView, string, bool) error {
	h.calls = append(h.calls, "wake")
	return nil
}

func (h *recordingHarness) stop(_ context.Context, _ *Daemon, in sessionStopInput) (protocol.SessionStopResult, error) {
	h.calls = append(h.calls, "stop")
	return in.result, nil
}

func TestSessionHarnessRegistryConformance(t *testing.T) {
	// A typed start path is checked against the real home folder, so the temp
	// home must not be reached through a link.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv("HOME", home)
	views := map[string]protocol.AgentView{}
	d, err := New(Config{NodeID: "n_here", HomeDir: home, StateDir: state, SocketPath: filepath.Join(state, "unused.sock"),
		ClaudeSessionsDir: t.TempDir(), PiSessionsDir: t.TempDir(), HarnessPaths: map[string]string{"fake": "unused"},
		testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if q, ok := params.(protocol.QueryAgent); ok && typ == "query.agent" {
				raw, err := json.Marshal(map[string]any{"agent": views[q.SessionID]})
				return raw, true, err
			}
			return json.RawMessage(`{}`), true, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	ctx := context.Background()
	view := func(id, harness string, change ...func(*protocol.AgentView)) protocol.AgentView {
		a := protocol.AgentView{SessionID: id, NodeID: "n_here", Harness: harness, NativeID: "native-" + id, Cwd: t.TempDir()}
		for _, f := range change {
			f(&a)
		}
		views[id] = a
		return a
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || err.Error() != want {
			t.Errorf("%s: error = %v, want %q", what, err, want)
		}
	}

	t.Run("registry", func(t *testing.T) {
		var names []string
		for _, h := range conformanceHarnesses() {
			names = append(names, h.name)
		}
		slices.Sort(names)
		for what, got := range map[string][]string{
			"defaultSessionHarnesses": slices.Sorted(maps.Keys(defaultSessionHarnesses())),
			"the daemon's sessions":   slices.Sorted(maps.Keys(d.sessionHarnesses)),
		} {
			if !slices.Equal(got, names) {
				t.Errorf("%s = %v, want %v", what, got, names)
			}
		}
		// cursor is worker-only: it has a launcher but no owner session harness.
		wantLaunchers := append(slices.Clone(names), "cursor")
		slices.Sort(wantLaunchers)
		if got := slices.Sorted(maps.Keys(d.launchers)); !slices.Equal(got, wantLaunchers) {
			t.Errorf("the daemon's launchers = %v, want %v", got, wantLaunchers)
		}
		for _, name := range names {
			if (&Daemon{}).sessionHarness(name) == nil {
				t.Errorf("a bare daemon has no %s harness", name)
			}
		}
	})

	t.Run("capabilities", func(t *testing.T) {
		for capability, c := range map[string]struct {
			has  func(sessionHarness) bool
			want []string
		}{
			"sessionStartPreparer":  {func(h sessionHarness) bool { _, ok := h.(sessionStartPreparer); return ok }, []string{"claude"}},
			"sessionLiveAttacher":   {func(h sessionHarness) bool { _, ok := h.(sessionLiveAttacher); return ok }, []string{"opencode"}},
			"sessionAttachPreparer": {func(h sessionHarness) bool { _, ok := h.(sessionAttachPreparer); return ok }, []string{"opencode"}},
			"sessionWaker":          {func(h sessionHarness) bool { _, ok := h.(sessionWaker); return ok }, []string{"agy", "claude", "codex", "opencode"}},
			"sessionStopper":        {func(h sessionHarness) bool { _, ok := h.(sessionStopper); return ok }, []string{"claude", "codex", "opencode", "pi"}},
		} {
			var got []string
			for name, h := range defaultSessionHarnesses() {
				if c.has(h) {
					got = append(got, name)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("%s = %v, want %v", capability, got, c.want)
			}
		}
	})

	t.Run("refusals", func(t *testing.T) {
		_, err := d.sessionStart(ctx, protocol.SessionStartRequest{Project: "shop", Harness: "nope"})
		refused("start", err, "session_start supports only Claude, OpenCode, Codex, Pi and Antigravity sessions")
		_, err = d.resumeAgent(ctx, view("s_nope", "nope"), "", "", false, nil)
		refused("resume", err, "Cannot resume this conversation here. Open it in the harness directly.")
		for _, name := range []string{"nope", "pi"} {
			view("s_wake_"+name, name)
			refused("wake "+name, d.wakeSessionOnce(ctx, "s_wake_"+name, "", true), name+" sessions cannot be woken")
		}
		for _, name := range []string{"codex", "opencode", "agy"} {
			view("s_wake_"+name, name)
			refused("wake "+name, d.wakeSessionOnce(ctx, "s_wake_"+name, "", false), "this session is woken only when its agent's autonomy is wake")
		}
		// Both stop at the shared guard, before claude would run.
		view("s_online", "claude", func(a *protocol.AgentView) { a.Online = true })
		refused("online Claude", d.wakeClaude(ctx, "s_online", "", true), "not an offline local Claude owner session")
		view("s_worker", "claude")
		d.workers["w"] = &worker{sessionID: "s_worker"}
		defer delete(d.workers, "w")
		refused("worker", d.wakeClaude(ctx, "s_worker", "", true), "workers cannot be woken")
		view("s_gone", "claude", func(a *protocol.AgentView) { a.Cwd = filepath.Join(a.Cwd, "gone") })
		refused("missing folder", d.wakeClaude(ctx, "s_gone", "", true), "session folder is gone")
	})

	t.Run("a new harness needs only the registry", func(t *testing.T) {
		fake := &recordingHarness{}
		d.sessionHarnesses["fake"] = fake
		defer delete(d.sessionHarnesses, "fake")
		called := func(what string, err error, want ...string) {
			t.Helper()
			if err != nil || !slices.Equal(fake.calls, want) {
				t.Errorf("%s: calls = %v, error = %v, want %v", what, fake.calls, err, want)
			}
			fake.calls = nil
		}
		r, err := d.sessionStartLocal(ctx, protocol.SessionStartRequest{Path: filepath.Join(home, "shop"), Create: true, Harness: "fake"})
		if !r.Background {
			t.Error("start: the record lost what prepareStart answered")
		}
		called("start", err, "prepareStart", "start")
		_, err = d.resumeAgent(ctx, view("s_resume", "fake"), "", "", false, nil)
		called("resume", err, "attachIfLive", "resume")
		view("s_wake", "fake")
		called("wake", d.wakeSessionOnce(ctx, "s_wake", "", false), "wake")

		live := view("s_live", "fake", func(a *protocol.AgentView) { a.Online = true })
		ls := &localSession{sessionID: live.SessionID, info: protocol.SessionInfo{Harness: "fake", NativeID: live.NativeID, Cwd: live.Cwd}}
		d.mu.Lock()
		d.sessions[key("fake", live.NativeID)] = ls
		d.mu.Unlock()
		called("attach", d.attachLive(ctx, live, ls), "beforeAttachLive")
		_, err = d.stopLocalHarness(ctx, live.SessionID)
		called("stop", err, "stop")
	})
}
