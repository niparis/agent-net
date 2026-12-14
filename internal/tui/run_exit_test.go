package tui

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/ptyproxy"
)

// closeSource records that the run let go of its daemon connection.
type closeSource struct {
	*fakeSource
	once   sync.Once
	closed chan struct{}
}

func (s *closeSource) Close() { s.once.Do(func() { close(s.closed) }) }

type exitRun struct {
	src    *closeSource
	forced chan struct{}
	done   chan error
}

// startExitRun runs the whole screen with no real terminal. change sets what
// the test is about.
func startExitRun(t *testing.T, ctx context.Context, change func(*runEnv)) *exitRun {
	t.Helper()
	input, keys := io.Pipe()
	t.Cleanup(func() { _ = keys.Close() })
	r := &exitRun{
		src:    &closeSource{fakeSource: &fakeSource{snap: fakeSnapshot()}, closed: make(chan struct{})},
		forced: make(chan struct{}),
		done:   make(chan error, 1),
	}
	var force sync.Once
	env := runEnv{
		input:     input,
		alive:     func() bool { return true },
		check:     10 * time.Millisecond,
		grace:     time.Second,
		forceExit: func() { force.Do(func() { close(r.forced) }) },
		options:   []tea.ProgramOption{tea.WithOutput(io.Discard), tea.WithWindowSize(120, 34)},
	}
	if change != nil {
		change(&env)
	}
	go func() { r.done <- run(ctx, r.src, env) }()
	return r
}

// wantExit waits for a clean return that closed the source.
func (r *exitRun) wantExit(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the screen did not exit")
	}
	select {
	case <-r.src.closed:
	default:
		t.Fatal("the source was not closed")
	}
}

func TestRunExitsWhenInputEnds(t *testing.T) {
	input, keys := io.Pipe()
	r := startExitRun(t, context.Background(), func(env *runEnv) { env.input = input })
	_ = keys.Close()
	r.wantExit(t)
}

func TestRunExitsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// A killed program sends no quit. It closes its input reader while the read
	// loop still uses it, a data race on Linux.
	var quit atomic.Bool
	r := startExitRun(t, ctx, func(env *runEnv) {
		env.options = append(env.options, tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
			if _, ok := msg.(tea.QuitMsg); ok {
				quit.Store(true)
			}
			return msg
		}))
	})
	cancel()
	r.wantExit(t)
	if !quit.Load() {
		t.Fatal("the program was killed, not quit")
	}
}

// wedgedOutput stands for a dead PTY: once wedged, a write never returns.
type wedgedOutput struct{ wedge, release chan struct{} }

func (w wedgedOutput) Write(p []byte) (int, error) {
	select {
	case <-w.wedge:
		<-w.release
	default:
	}
	return len(p), nil
}

func TestRunForcesExitWhenTeardownIsWedged(t *testing.T) {
	out := wedgedOutput{wedge: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	r := startExitRun(t, ctx, func(env *runEnv) {
		env.grace = 50 * time.Millisecond
		env.options = append(env.options, tea.WithOutput(out))
	})
	close(out.wedge)
	cancel()
	select {
	case <-r.forced:
	case <-time.After(time.Second):
		t.Error("no forced exit")
	}
	close(out.release)
	r.wantExit(t)
}

func TestRunExitsWhenTheTerminalIsGone(t *testing.T) {
	var gone atomic.Bool
	r := startExitRun(t, context.Background(), func(env *runEnv) {
		env.alive = func() bool { return !gone.Load() }
	})
	gone.Store(true)
	r.wantExit(t)
}

func TestExecProcessSetsTheProxyContext(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxKey{}, "run")
	m := newModel(120, 34)
	var got context.Context
	m.execProcess = func(c tea.ExecCommand, _ tea.ExecCallback) tea.Cmd {
		got = c.(*ptyproxy.Proxy).Ctx
		return nil
	}
	withExecContext(&m, ctx)
	m.execProcess(ptyproxy.New(nil), nil)
	if got != ctx {
		t.Fatalf("proxy context %v", got)
	}
}

type ctxKey struct{}
