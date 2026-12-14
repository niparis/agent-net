package tui

import (
	"context"
	"io"
	"os"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/executable"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/ptyproxy"
	"golang.org/x/term"
)

// Run shows the screen until the person quits, ctx ends or the terminal goes
// away. It uses the alternate screen and needs no mouse.
func Run(ctx context.Context, src Source, versions ...string) error {
	env := runEnv{
		alive:     terminalAlive(),
		check:     terminalCheck,
		grace:     shutdownGrace,
		forceExit: func() { os.Exit(1) },
	}
	// Without a terminal on stdin, Bubble Tea opens the terminal itself.
	if term.IsTerminal(int(os.Stdin.Fd())) {
		env.input = os.Stdin
	}
	return run(ctx, src, env, versions...)
}

const (
	terminalCheck = 2 * time.Second
	shutdownGrace = 2 * time.Second
)

// runEnv is what Run takes from the process. Tests replace it.
type runEnv struct {
	input     io.Reader   // nil lets Bubble Tea open the terminal itself
	alive     func() bool // false once the terminal the process started with is gone
	check     time.Duration
	grace     time.Duration // how long a teardown may take before forceExit
	forceExit func()
	options   []tea.ProgramOption
}

// goneReader reports the end of the input. Bubble Tea drops it silently and
// keeps polling the daemon.
type goneReader struct {
	io.Reader
	gone func()
}

func (r goneReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if ptyproxy.InputGone(err) {
		r.gone()
	}
	return n, err
}

// goneFile is goneReader for a terminal. It stays a file so that Bubble Tea and
// ptyproxy can set raw mode and cancel a read.
type goneFile struct {
	*os.File
	gone func()
}

func (f goneFile) Read(p []byte) (int, error) {
	return goneReader{f.File, f.gone}.Read(p)
}

// TerminalFile is the file behind the wrapper, for ptyproxy.
func (f goneFile) TerminalFile() *os.File { return f.File }

// withExecContext makes an entered command end with the screen.
func withExecContext(m *Model, ctx context.Context) {
	next := m.execProcess
	if next == nil {
		next = tea.Exec
	}
	m.execProcess = func(c tea.ExecCommand, done tea.ExecCallback) tea.Cmd {
		if proxy, ok := c.(*ptyproxy.Proxy); ok {
			proxy.Ctx = ctx
		}
		return next(c, done)
	}
}

func run(ctx context.Context, src Source, env runEnv, versions ...string) error {
	// runCtx is cancelled only through die, so the teardown below is ready
	// before anything sees it end.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	// teardown drops the daemon connection at once and bounds the rest: a dead
	// terminal can block Bubble Tea, and a dead daemon can block Close.
	var once sync.Once
	var watchdog *time.Timer
	closed := make(chan struct{})
	teardown := func() {
		once.Do(func() {
			watchdog = time.AfterFunc(env.grace, env.forceExit)
			go func() {
				defer close(closed)
				src.Close()
			}()
		})
	}
	defer func() {
		teardown()
		<-closed
		watchdog.Stop()
	}()
	die := func() {
		ignoreTerminalStop()
		teardown()
		cancel()
	}
	defer context.AfterFunc(ctx, die)()
	go func() {
		tick := time.NewTicker(env.check)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				if !env.alive() {
					die()
					return
				}
			}
		}
	}()

	// The TUI asks for the background from Init, as a Bubble Tea command.
	// Non-TUI commands never query the terminal.
	m := New(src)
	version := ""
	if len(versions) > 0 {
		version = versions[0]
	}
	attempted := restoreRestart(&m, version)
	path := restartExecutable()
	m.restart = &restartState{changed: executable.Changed(path), version: version, attempted: attempted}
	m.herdrSocket = herdrSocketOf(os.Getenv("HERDR_ENV"), os.Getenv("HERDR_SOCKET_PATH"))
	if m.herdrSocket != "" {
		m.herdrPaneID = os.Getenv("HERDR_PANE_ID")
	}
	withExecContext(&m, runCtx)
	// The caller's context is the only handler of SIGINT, SIGTERM and SIGHUP.
	// Bubble Tea's own handler drops SIGTERM while an entered command runs.
	opts := []tea.ProgramOption{tea.WithoutSignalHandler()}
	switch in := env.input.(type) {
	case nil:
	case *os.File:
		opts = append(opts, tea.WithInput(goneFile{in, die}))
	default:
		opts = append(opts, tea.WithInput(goneReader{in, die}))
	}
	opts = append(opts, env.options...)
	for {
		p := tea.NewProgram(m, opts...)
		if receiver, ok := src.(interface {
			SetUIPush(func(protocol.UIRequest))
		}); ok {
			receiver.SetUIPush(func(q protocol.UIRequest) { p.Send(q) })
		}
		// Quit, never tea.WithContext: Bubble Tea kills a program whose context
		// ends and closes the input reader while its read loop still uses it.
		stop := context.AfterFunc(runCtx, p.Quit)
		final, err := p.Run()
		stop()
		if err == nil && runCtx.Err() == nil {
			m = final.(Model)
			if m.restart.requested {
				v := m.restart.target
				if v == "" {
					v = m.snap.Version
				}
				if v == "" {
					v = "unknown"
				}
				m.restart.target = v
				if m.execUpdate(path, os.Args, execRestart) != nil {
					m.restart.requested = false
					m.restart.failed = true
					m.fail("New version " + v + " installed; press q and start agent-net tui again")
					continue
				}
			}
		}
		if runCtx.Err() != nil {
			return nil
		}
		return err
	}
}

// herdrSocketOf is the herdr server socket when this terminal runs inside
// herdr (HERDR_ENV is 1), else "".
func herdrSocketOf(env, socket string) string {
	if env != "1" || socket == "" {
		return ""
	}
	return socket
}
