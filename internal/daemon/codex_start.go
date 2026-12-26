package daemon

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Codex starts and resumes (decision 0249).
//
// The answer of thread/start or thread/resume names the thread, so the daemon
// registers that thread and never searches for it. Codex starts one
// `agent-net mcp --codex` process per thread, and the thread's config puts the
// start's reference in that process's environment. The process sends it as
// start_ref in its first hello, when Codex has not told it the thread yet.

// codexStarts keeps the thread of each start this daemon launched.
type codexStarts struct {
	mu sync.Mutex
	m  map[string]*codexStart
}

type codexStart struct {
	answered chan struct{} // closed when thread is final
	thread   string        // "" when the launch failed
}

// open notes a start before Codex is asked, because Codex may start the
// thread's MCP process before it answers. The returned function records the
// thread of the answer; "" forgets the start. Only its first call counts.
func (s *codexStarts) open(ref string) func(thread string) {
	if ref == "" {
		return func(string) {}
	}
	start := &codexStart{answered: make(chan struct{})}
	s.mu.Lock()
	if s.m == nil {
		s.m = map[string]*codexStart{}
	}
	s.m[ref] = start
	s.mu.Unlock()
	var once sync.Once
	return func(thread string) {
		once.Do(func() {
			s.mu.Lock()
			start.thread = thread
			if thread == "" && s.m[ref] == start {
				delete(s.m, ref)
			}
			s.mu.Unlock()
			close(start.answered)
		})
	}
}

func (s *codexStarts) get(ref string) *codexStart {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[ref]
}

// codexLaunchEnv puts the start's reference in the environment of the thread's
// agent-net MCP process. Codex merges this into the server the owner's config
// defines, and refuses a thread whose config names an unknown one.
func (d *Daemon) codexLaunchEnv(ref string) map[string]any {
	if ref == "" || !codexConfigDefinesAgentNet(codexHome(d.cfg)) {
		return nil
	}
	return map[string]any{"agent-net": map[string]any{"env": map[string]string{protocol.StartIDEnv: ref}}}
}

// codexLaunched registers the thread that a thread/start or thread/resume
// answer names. cwd is the folder the daemon asked for.
func (d *Daemon) codexLaunched(answer json.RawMessage, thread, cwd string) {
	a := d.codexAdapter()
	if a == nil {
		return
	}
	var tr codexThreadRead
	_ = json.Unmarshal(answer, &tr) // the caller has read the thread ID from it
	th := codexThreadFrom(tr)
	th.ID, th.Cwd = thread, firstNonEmpty(th.Cwd, cwd)
	a.launched(th)
}

// matchCodexStart finds the session of the start an MCP process names in its
// first hello. It waits, within the hello's own deadline, for Codex to answer
// the start and for the session to be registered. reason says why there is no
// session.
func (d *Daemon) matchCodexStart(ref string, deadline, tick <-chan time.Time) (ls *localSession, thread, reason string) {
	if ref == "" {
		return nil, "", "no start_ref"
	}
	start := d.codexStarts.get(ref)
	if start == nil {
		return nil, "", "unknown start_ref"
	}
	select {
	case <-start.answered:
		thread = start.thread
	case <-deadline:
		return nil, "", "Codex has not answered the start"
	}
	if thread == "" {
		return nil, "", "the start failed"
	}
	for {
		d.mu.Lock()
		ls = d.sessions[key("codex", thread)]
		ready := ls != nil && ls.sessionID != ""
		d.mu.Unlock()
		if ready {
			return ls, thread, ""
		}
		select {
		case <-deadline:
			return nil, thread, "the thread has no session yet"
		case <-tick:
		}
	}
}

func (d *Daemon) logCodexHello(p helloParams, pid int, thread, reason string) {
	outcome := "claimed"
	if reason != "" {
		outcome = "skipped reason=" + reason
	}
	d.Logf("codex mcp hello: start_ref=%q thread=%q pid=%d version=%s daemon=%s %s", p.StartRef, thread, pid,
		firstNonEmpty(p.Version, "(unknown)"), d.helloVersion(), outcome)
}
