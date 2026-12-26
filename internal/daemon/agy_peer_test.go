package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestAgyPeerKeepsStartWorkspace(t *testing.T) {
	d := &Daemon{}
	for _, raw := range []string{`{"conversationId":"one","workspacePaths":["/work/demo"],"event":"SessionStart"}`, `{"conversationId":"one","event":"PreInvocation"}`} {
		if err := d.recordAntigravity(json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	e := d.agyEvents["one"]
	if len(e.WorkspacePaths) != 1 || e.WorkspacePaths[0] != "/work/demo" {
		t.Fatalf("lost start workspace: %+v", e)
	}
}

func TestAgyPeerEnterArgv(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	cwd := t.TempDir()
	n, _, id := enterNode(t, g, "agy", protocol.SessionInfo{NativeID: "test-conversation", PID: 1, Cwd: cwd}, bins, nil)
	p := enterOf(t, n, id, "")
	if len(p.Argv) != 3 || p.Argv[0] != bins["agy"] || p.Argv[1] != "--conversation" || p.Argv[2] != "test-conversation" || p.Dir != filepath.Clean(cwd) {
		t.Fatalf("enter: %+v", p)
	}
	_ = context.Background()
}

func TestAgyPeerDiscoveryAndHooks(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	summaryPath := fakeAgySummaries(t)
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) { c.AgySummaries = summaryPath }})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	db, err := openAgySummaryWriter(a.summaries)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO conversation_summaries(conversation_id,title,parent_conversation_id) VALUES ('main','A title',NULL),('child','Sub','main'),('worker','Worker',NULL)`); err != nil {
		t.Fatal(err)
	}
	n.d.wmu.Lock()
	n.d.workers["w_test"] = &worker{id: "w_test", harness: "agy", nativeID: "worker"}
	n.d.wmu.Unlock()
	hook := func(id, event string, idle bool) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"conversationId": id, "event": event, "workspacePaths": []string{cwd}, "fullyIdle": idle})
		if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
	}
	hook("main", "SessionStart", false)
	hook("child", "SessionStart", false)
	hook("worker", "SessionStart", false)
	a.refresh()
	if !a.has("main", cmd.Process.Pid) || a.has("child", cmd.Process.Pid) || a.has("worker", cmd.Process.Pid) {
		t.Fatal("bad peer discovery")
	}
	n.d.mu.Lock()
	info := n.d.sessions[key("agy", "main")].info
	n.d.mu.Unlock()
	if info.Name != "A title" || info.Status != "unknown" {
		t.Fatalf("initial: %+v", info)
	}
	hook("main", "PreInvocation", false)
	a.refresh()
	n.d.mu.Lock()
	info = n.d.sessions[key("agy", "main")].info
	n.d.mu.Unlock()
	if info.Status != "busy" {
		t.Fatalf("busy: %+v", info)
	}
	hook("main", "Stop", true)
	a.refresh()
	n.d.mu.Lock()
	info = n.d.sessions[key("agy", "main")].info
	n.d.mu.Unlock()
	if info.Status != "idle" {
		t.Fatalf("idle: %+v", info)
	}
	// A Stop with fullyIdle false means the main loop finished while
	// background work still runs. The main prompt is idle then too.
	hook("main", "Stop", false)
	a.refresh()
	n.d.mu.Lock()
	info = n.d.sessions[key("agy", "main")].info
	n.d.mu.Unlock()
	if info.Status != "idle" {
		t.Fatalf("background stop: %+v", info)
	}
	cmd.Process.Kill()
	cmd.Wait()
	a.refresh()
	if a.has("main", cmd.Process.Pid) {
		t.Fatal("dead process still discovered")
	}
}

// startRecordedFakeAgy is a live fake agy whose SessionStart hook the daemon
// has recorded, as it is for a real agy. Its folder is the test's cwd. The
// folder read works while the hook is recorded, so the test controls when a
// read fails: lsof on a loaded Mac must not decide whether the hook records.
func startRecordedFakeAgy(t *testing.T) (n *node, a *agyAdapter, pid int, cwd string) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	n = startNode(t, g, nodeOpts{})
	cwd = t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	real, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	setAgyFolderRead(t, func(int) string { return real })
	a = n.d.adapters["agy"].(*agyAdapter)
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{cwd}})
	if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	return n, a, cmd.Process.Pid, cwd
}

// setAgyFolderRead makes the discovery read every agy folder with read, until
// the test ends.
func setAgyFolderRead(t *testing.T, read func(pid int) string) {
	t.Helper()
	agyFolderSeam.Store(&read)
	t.Cleanup(func() { agyFolderSeam.Store(nil) })
}

// setAgyProcess makes the process list show only pid, with the command line args.
func setAgyProcess(t *testing.T, pid int, args ...string) {
	t.Helper()
	oldList, oldArgs := processList, processArgs
	processList = func() []int { return []int{pid} }
	processArgs = func(p int) []string {
		if p == pid {
			return args
		}
		return nil
	}
	t.Cleanup(func() { processList, processArgs = oldList, oldArgs })
}

// A live agy stays discovered when its folder read fails. lsof can take longer
// than its limit on a loaded Mac, and an empty read used to drop the session.
func TestAgyPeerKeepsLiveSessionWhenFolderReadFails(t *testing.T) {
	n, a, pid, _ := startRecordedFakeAgy(t)
	a.refresh()
	if !a.has("main", pid) {
		t.Fatal("live agy not discovered before the read fails")
	}
	n.d.mu.Lock()
	before := n.d.sessions[key("agy", "main")].info.Cwd
	n.d.mu.Unlock()
	setAgyFolderRead(t, func(int) string { return "" })
	a.refresh()
	if !a.has("main", pid) {
		t.Fatal("a failed folder read dropped a live agy from discovery")
	}
	n.d.mu.Lock()
	after := n.d.sessions[key("agy", "main")].info.Cwd
	n.d.mu.Unlock()
	if after != before {
		t.Fatalf("failed read changed the folder: %q, was %q", after, before)
	}
}

// A live agy whose folder cannot be read yet is registered with the folder its
// hook names, so a read that fails from the first pass still discovers it.
func TestAgyPeerRegistersLiveSessionFromItsHookFolderWhenReadFails(t *testing.T) {
	n, a, pid, cwd := startRecordedFakeAgy(t)
	setAgyFolderRead(t, func(int) string { return "" })
	a.refresh()
	if !a.has("main", pid) {
		t.Fatal("a failed folder read on the first pass dropped a live agy")
	}
	want, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	n.d.mu.Lock()
	got := n.d.sessions[key("agy", "main")].info.Cwd
	n.d.mu.Unlock()
	if got != want {
		t.Fatalf("folder = %q, want the hook's %q", got, want)
	}
}

// A live agy that really runs in a folder none of its hook's paths names stays
// out of discovery: a read that works is still a mismatch.
func TestAgyPeerDropsLiveSessionRunningOutsideItsHookFolder(t *testing.T) {
	_, a, pid, _ := startRecordedFakeAgy(t)
	a.refresh()
	if !a.has("main", pid) {
		t.Fatal("live agy not discovered before its folder is read elsewhere")
	}
	elsewhere := t.TempDir()
	setAgyFolderRead(t, func(int) string { return elsewhere })
	a.refresh()
	if a.has("main", pid) {
		t.Fatal("agy that runs outside its hook's folder was discovered")
	}
}

func TestAgyPeerMCPBinding(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{cwd}})
	if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	a.refresh()
	for _, tc := range []struct {
		id    string
		pid   int
		bound bool
	}{{"main", cmd.Process.Pid, true}, {"other", cmd.Process.Pid, false}, {"main", os.Getpid(), false}} {
		lc := &localConn{d: n.d}
		_, err := lc.helloInteractiveAgy(helloParams{NativeID: tc.id}, tc.pid)
		if err != nil {
			t.Fatal(err)
		}
		if (lc.ls != nil) != tc.bound {
			t.Fatalf("id=%s pid=%d bound=%v", tc.id, tc.pid, lc.ls != nil)
		}
	}
}

func TestAgyPeerDeliveryHooks(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	hook := func(event string, idle bool) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": event, "workspacePaths": []string{cwd}, "fullyIdle": idle})
		out, err := n.d.antigravityHook(raw, cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	hook("SessionStart", false)
	hook("PreInvocation", false)
	a.refresh()
	m := protocol.Message{ID: "m_1", Body: "Hello", From: "s_sender", FromName: "Sender", FromHarness: "codex"}
	r := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: cmd.Process.Pid, Status: "busy"}, m)
	if !r.Queued || r.Delivered {
		t.Fatalf("queued: %+v", r)
	}
	// The Stop hook records the delivery intent within 500 ms (takePending). A
	// slower call leaves the message queued, and the next Stop returns it.
	eventually(t, "Hello returned by a Stop hook", func() bool {
		out := hook("Stop", true)
		return out["decision"] == "continue" && strings.Contains(fmt.Sprint(out["reason"]), "Hello")
	})
	r = a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: cmd.Process.Pid, Status: "unknown"}, protocol.Message{ID: "m_2", Body: "Next"})
	if !r.Queued || !strings.Contains(r.Detail, "next turn") {
		t.Fatalf("waiting: %+v", r)
	}
	// A hook that cannot record the delivery intent within its 500 ms budget
	// leaves the message queued for the next hook call. Antigravity calls
	// PreInvocation on every turn, so poll it the same way.
	eventually(t, "Next injected by a PreInvocation hook", func() bool {
		b, _ := json.Marshal(hook("PreInvocation", false))
		return strings.Contains(string(b), `"userMessage"`) && strings.Contains(string(b), "Next")
	})
}

func fakeInteractiveAgy(t *testing.T, cwd string, env []string) *exec.Cmd {
	t.Helper()
	cmd, _ := startFakeAgy(t, cwd, env)
	return cmd
}

func fakeAgyExecutable(t *testing.T) string {
	t.Helper()
	// bash, not sh: the /bin/sh of macOS execs a second shell, and in that
	// moment the process does not read as agy.
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "agy")
	if err := os.Symlink(bash, path); err != nil {
		t.Fatal(err)
	}
	return path
}

// startFakeAgy runs a process named agy that reads its standard input. A test
// types a first line into it to stand for the owner's first prompt.
func startFakeAgy(t *testing.T, cwd string, env []string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	// cat is not the last command: a shell that is bash, as on macOS, would
	// exec it, and the process would stop being agy.
	cmd := exec.Command("bash", "-c", "exec -a agy \"$1\" -c 'cat; :'", "bash", fakeAgyExecutable(t))
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	eventually(t, "fake agy process", func() bool { args := osProcessArgs(cmd.Process.Pid); return len(args) > 0 && args[0] == "agy" })
	return cmd, in
}
func fakeAgySummaries(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "summaries.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, parent_conversation_id TEXT)`); err != nil {
		t.Fatal(err)
	}
	return path
}

func openAgySummaryWriter(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
}

// agyHerdrRig is an agy session "main" in pane w1:p1 of a fake herdr. When own
// is false that herdr plays the owner's own herdr, not agent-net's.
type agyHerdrRig struct {
	g   *testGateway
	n   *node
	cmd *exec.Cmd
	f   *fakeHerdr
	cwd string
}

func startAgyInHerdr(t *testing.T, own bool) *agyHerdrRig {
	t.Helper()
	return startAgyInHerdrCfg(t, own, nil)
}

// startAgyInHerdrCfg is startAgyInHerdr with a hook on the daemon's config.
// The hook runs before the daemon starts: a field set after start is read by
// the daemon's goroutines without a lock.
func startAgyInHerdrCfg(t *testing.T, own bool, mutate func(*Config)) *agyHerdrRig {
	t.Helper()
	return startAgyInHerdrAt(t, own, t.TempDir(), mutate)
}

// startAgyInHerdrAt is startAgyInHerdrCfg with the folder the agy session runs
// in, so a test can run it in a repo the gateway knows.
func startAgyInHerdrAt(t *testing.T, own bool, cwd string, mutate func(*Config)) *agyHerdrRig {
	t.Helper()
	f := newFakeHerdr(t)
	ownSocket := filepath.Join(f.dir, "other.sock")
	if own {
		ownSocket = f.sock
	}
	script := `#!/bin/sh
case "$1 $2" in
 "session list") printf '{"sessions":[{"name":"agent-net","running":true,"socket_path":"%s"}]}\n' "$FAKE_AGY_OWN" ;;
 "pane list") cat "$FAKE_AGY_HERDR/panes" ;;
 "pane process-info") cat "$FAKE_AGY_HERDR/info-$4" ;;
 "pane read") printf '%s\n' "$*" >> "$FAKE_AGY_HERDR/reads"; n=$(grep -c "pane read" "$FAKE_AGY_HERDR/reads"); if [ -e "$FAKE_AGY_HERDR/gate-$n" ]; then : > "$FAKE_AGY_HERDR/paused-$n"; while [ -e "$FAKE_AGY_HERDR/gate-$n" ]; do sleep 0.01; done; fi; cat "$FAKE_AGY_HERDR/screen" ;;
 "pane send-text") n=$(cat "$FAKE_AGY_HERDR/sent" 2>/dev/null | grep -c '^pane send-text ' || true); n=$((n + 1)); if [ -e "$FAKE_AGY_HERDR/gate-text-$n" ]; then : > "$FAKE_AGY_HERDR/paused-text-$n"; while [ -e "$FAKE_AGY_HERDR/gate-text-$n" ]; do sleep 0.01; done; fi; printf '%s\n' "$*" >> "$FAKE_AGY_HERDR/sent" ;;
 "pane send-keys") printf '%s\n' "$*" >> "$FAKE_AGY_HERDR/sent" ;;
 *) exit 1 ;;
esac
`
	writeExecutable(t, f.bin, script)
	t.Setenv("FAKE_AGY_HERDR", f.dir)
	t.Setenv("FAKE_AGY_OWN", ownSocket)
	env := []string{"HERDR_ENV=1", "HERDR_PANE_ID=w1:p1", "HERDR_SOCKET_PATH=" + f.sock, "HERDR_BIN_PATH=" + f.bin}
	cmd := fakeInteractiveAgy(t, cwd, env)
	fakeProcessEnviron(t, cmd.Process.Pid, env)
	f.panes(t, `{"pane_id":"w1:p1"}`)
	f.holds(t, "w1:p1", cmd.Process.Pid)
	rig := &agyHerdrRig{n: nil, cmd: cmd, f: f, cwd: cwd}
	rig.setScreen(t, agyScreenEmpty)
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.HarnessPaths = map[string]string{"herdr": f.bin}
		if mutate != nil {
			mutate(c)
		}
	}})
	rig.n, rig.g = n, g
	return rig
}

// fakeProcessEnviron makes pid show env. Recent macOS returns no environment
// for another process from kern.procargs2, so the herdr variables of a fake
// agy would not be seen there.
func fakeProcessEnviron(t *testing.T, pid int, env []string) {
	t.Helper()
	old := swapProcessEnviron(func(prev func(int) []string) func(int) []string {
		return func(p int) []string {
			if p == pid {
				return env
			}
			return prev(p)
		}
	})
	t.Cleanup(func() { setProcessEnviron(old) })
}

func (r *agyHerdrRig) adapter() *agyAdapter { return r.n.d.adapters["agy"].(*agyAdapter) }

// hook sends an agy hook of "main" from its process to the current daemon.
func (r *agyHerdrRig) hook(t *testing.T, event string, idle bool) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": event, "workspacePaths": []string{r.cwd}, "fullyIdle": idle})
	out, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// settle refreshes the adapter until it holds the session as open. One refresh
// can miss the process check on a busy machine, and a message delivered to a
// session the adapter does not hold is refused as "no longer open". After a
// daemon restart the new adapter holds nothing until its first refresh.
func (r *agyHerdrRig) settle(t *testing.T) {
	t.Helper()
	eventually(t, "the adapter holds the agy session", func() bool {
		a := r.adapter()
		a.refresh()
		a.mu.Lock()
		defer a.mu.Unlock()
		peer, ok := a.peers["main"]
		return ok && peer.PID == r.cmd.Process.Pid
	})
}

func (r *agyHerdrRig) deliver(id, body string) Result {
	return r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, protocol.Message{ID: id, Body: body})
}

// typed is every send-text and send-keys call the fake herdr received.
func (r *agyHerdrRig) typed() string {
	data, _ := os.ReadFile(filepath.Join(r.f.dir, "sent"))
	return string(data)
}

// screenReads counts the visible-screen reads of the fake herdr.
func (r *agyHerdrRig) screenReads() int {
	data, _ := os.ReadFile(filepath.Join(r.f.dir, "reads"))
	return strings.Count(string(data), "pane read")
}

// queueDirect puts a message in the adapter's queue without a delivery, so a
// test can check what the discovery pass does on its own.
func (r *agyHerdrRig) queueDirect(id, body string) {
	a := r.adapter()
	a.mu.Lock()
	a.pending["main"] = append(a.pending["main"], protocol.Message{ID: id, Body: body})
	a.mu.Unlock()
}

// setScreen is the visible screen the fake herdr returns to a pane read.
func (r *agyHerdrRig) setScreen(t *testing.T, screen string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.f.dir, "screen"), []byte(screen), 0o600); err != nil {
		t.Fatal(err)
	}
}

// These screens are text captured from agy 1.5.21 in a herdr pane. Only the
// path and the account line are left out. The rule rows and the prompt are
// what the daemon reads; the colour of the input line tells a hint from a
// draft.
const agyRule = "──────────────────────────────────────────────────────"

const agyScreenEmpty = "\r\n" + agyRule + "\r\n" +
	"> \r\n" +
	agyRule + "\r\n" +
	"? for shortcuts            auto · Gemini 4 Neon · high\r\n"

const agyScreenPlaceholder = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m>\x1b[0m \x1b[0m\x1b[38;5;8mAuto mode: edits & safe commands auto-approved (...\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;8mFailed to save setti...\x1b[0m    \x1b[0m\x1b[38;5;3mauto\x1b[0m\x1b[2m · Gemini 4 Neon · high\x1b[0m\r\n"

const agyScreenDraft = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m>\x1b[0m owner's half-typed draft\r\n" +
	"\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;3mauto\x1b[0m\x1b[2m · Gemini 4 Neon · high\x1b[0m\r\n"

// agy leaves a startup log line on the prompt row until its next repaint,
// but the hint below the box says the input is empty.
const agyScreenStartupLog = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m> \x1b[0mI1201 16:22:04.843080 554 manager.go:1195] Full redraw completed\x1b[0m\x1b[38;5;8m───────────────\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;8m? for shortcuts                                      \x1b[0m\x1b[38;5;3mauto\x1b[0m\x1b[2m · Gemini 4 Neon · high\x1b[0m\r\n"

// A drawn box can still hold a startup log line the app has not repainted;
// the hint below says the input itself is empty.
const agyScreenStaleLog = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m> \x1b[0mI1201 16:22:04.843080 554 manager.go:1195] Full redraw completed\r\n" +
	"\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;8m? for shortcuts                                      \x1b[0m\x1b[38;5;3mauto\x1b[0m\x1b[2m · Gemini 4 Neon · high\x1b[0m\r\n"

const agyScreenPaste = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m>\x1b[0m [Pasted text #1 +26 lines]\r\n" +
	"\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;3mauto\x1b[0m\x1b[2m · Gemini 4 Neon · high\x1b[0m\r\n"

// While agy works, its footer draws a working hint instead of "? for
// shortcuts". "esc to interrupt generation" is a hint agy 1.5.x draws (its
// strings contain it); the spinner line is a sample of that state.
const agyScreenWorking = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m>\x1b[0m \r\n" +
	"\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[2m⣾ Working  esc to interrupt generation\x1b[0m\r\n"

// A stale repaint could leave the idle hint on screen while the working hint
// is already drawn. The working hint wins: the main prompt is not idle.
const agyScreenStaleHintWorking = "\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;12m>\x1b[0m \r\n" +
	"\x1b[0m\x1b[38;5;8m" + agyRule + "\x1b[0m\r\n" +
	"\x1b[0m\x1b[38;5;8m? for shortcuts                                      \x1b[0m\r\n" +
	"\x1b[2m⣾ Working  esc to interrupt generation\x1b[0m\r\n"

func TestAgyInputHasDraft(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		want   bool
	}{
		{"empty box", agyScreenEmpty, false},
		{"dim hint", agyScreenPlaceholder, false},
		{"owner's draft", agyScreenDraft, true},
		{"paste chip", agyScreenPaste, true},
		{"startup log on the box row", agyScreenStartupLog, false},
		{"stale log over a drawn box", agyScreenStaleLog, false},
		{"no box to read", "agy is drawing\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agyInputHasDraft(tc.screen); got != tc.want {
				t.Fatalf("draft = %t, want %t, screen %q", got, tc.want, tc.screen)
			}
		})
	}
}

// agyFixture reads a screen captured from agy 1.5.x while two subagents and a
// background task ran under the main prompt. The captures are sanitized: the
// transcript words, versions, hashes, track labels and the home path are
// neutral text. The ANSI styling, rules, input box, subagent rows, spinner and
// footer are as captured.
func agyFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "agy", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// agyReplaceOnce edits a captured screen at one place. The edit must match
// exactly once, so a fixture change cannot silently miss its target.
func agyReplaceOnce(t *testing.T, screen, old, replacement string) string {
	t.Helper()
	if n := strings.Count(screen, old); n != 1 {
		t.Fatalf("%q occurs %d times in the fixture, want 1", old, n)
	}
	return strings.Replace(screen, old, replacement, 1)
}

// agyDraftUnderPanel types a draft into the idle box of the subagent layout.
// The text has no dim colour, so it reads as the owner's draft.
func agyDraftUnderPanel(t *testing.T) string {
	t.Helper()
	return agyReplaceOnce(t, agyFixture(t, "agy-subagents-idle.ansi"),
		"\x1b[38;5;12m>\x1b[0m\n", "\x1b[38;5;12m>\x1b[0m half-typed draft\n")
}

// agySpinnerUnderIdleHint keeps agy's spinner row and tip above the box and
// puts the idle hint back in the footer, as a stale repaint can. The spinner
// alone says the main loop works.
func agySpinnerUnderIdleHint(t *testing.T) string {
	t.Helper()
	return agyReplaceOnce(t, agyFixture(t, "agy-subagents-working.ansi"),
		"esc to cancel", "? for shortcuts")
}

// The subagent panel sits under the input box, so the box is the pair of rules
// whose first row holds the prompt. The last two rules on the screen are the
// panel's rows, which are not a draft.
func TestAgyInputHasDraftWithSubagentPanel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		want   bool
	}{
		{"empty box above the panel", agyFixture(t, "agy-subagents-idle.ansi"), false},
		{"owner's draft above the panel", agyDraftUnderPanel(t), true},
		{"working box above the panel", agyFixture(t, "agy-subagents-working.ansi"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agyInputHasDraft(tc.screen); got != tc.want {
				t.Fatalf("draft = %t, want %t", got, tc.want)
			}
		})
	}
}

// agyPromptIdle needs an empty input box and no working sign. The idle hint is
// not required: with a subagent panel agy blanks the footer's left side.
func TestAgyPromptIdle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		want   bool
	}{
		{"empty box with the shortcuts hint", agyScreenEmpty, true},
		{"empty box with a dim placeholder", agyScreenPlaceholder, true},
		{"empty box above the subagent panel", agyFixture(t, "agy-subagents-idle.ansi"), true},
		{"owner's draft above the subagent panel", agyDraftUnderPanel(t), false},
		{"working footer above the subagent panel", agyFixture(t, "agy-subagents-working.ansi"), false},
		{"spinner above the box under the idle hint", agySpinnerUnderIdleHint(t), false},
		{"stale hint while working", agyScreenStaleHintWorking, false},
		{"no readable box", "agy is drawing\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agyPromptIdle(tc.screen); got != tc.want {
				t.Fatalf("idle = %t, want %t", got, tc.want)
			}
		})
	}
}

// The owner's half-typed draft in agy's input box belongs to him. agent-net
// does not type into it, and the message waits until the box is empty again.
func TestAgyPaneDraftKeepsMessageQueued(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.adapter().refresh()
	r.setScreen(t, agyScreenDraft)
	if res := r.deliver("m_draft", "hello pane"); !res.Queued {
		t.Fatalf("delivered over the owner's draft: %+v", res)
	}
	if data := r.typed(); data != "" {
		t.Fatalf("typed over the owner's draft: %s", data)
	}
	if got := r.pending(); got != 1 {
		t.Fatalf("pending = %d, want the message held", got)
	}
	r.setScreen(t, agyScreenEmpty)
	eventually(t, "the message is typed once the box is empty", func() bool {
		r.adapter().refresh()
		data := r.typed()
		return strings.Contains(data, "\x1b[200~hello pane") && strings.HasSuffix(strings.TrimSpace(data), "pane send-keys w1:p1 enter") && r.pending() == 0
	})
}

// A Stop hook with fullyIdle false means the main loop finished while
// background work, such as subagents, still runs. The main prompt is idle, so
// a message is typed into an empty box and the status says idle.
func TestAgyBackgroundStopDeliversToAnEmptyPrompt(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", false)
	r.adapter().refresh()
	if got := agyStatus(r.n.d); got != "idle" {
		t.Fatalf("status = %q, want idle", got)
	}
	r.setScreen(t, agyScreenEmpty)
	if res := r.deliver("m_background", "hello background"); !typedOK(res) {
		t.Fatalf("delivery: %+v", res)
	}
	data := r.typed()
	if !strings.Contains(data, "pane send-text w1:p1 \x1b[200~hello background") ||
		!strings.Contains(data, "pane send-keys w1:p1 enter") {
		t.Fatalf("calls: %s", data)
	}
	// The typed message starts a turn, so a second message waits for it.
	r.adapter().refresh()
	if got := agyStatus(r.n.d); got != "busy" {
		t.Fatalf("status after typing = %q, want busy", got)
	}
	if res := r.deliver("m_second", "second message"); !res.Queued {
		t.Fatalf("second delivery: %+v", res)
	}
}

// The subagent panel is drawn under the input box while the main prompt is
// idle. The message is typed into the empty box as it would be without it.
func TestAgyBackgroundStopDeliversWhileSubagentsRun(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", false)
	r.adapter().refresh()
	r.setScreen(t, agyFixture(t, "agy-subagents-idle.ansi"))
	if res := r.deliver("m_panel", "hello panel"); !typedOK(res) {
		t.Fatalf("delivery: %+v", res)
	}
	data := r.typed()
	if !strings.Contains(data, "pane send-text w1:p1 \x1b[200~hello panel") ||
		!strings.Contains(data, "pane send-keys w1:p1 enter") {
		t.Fatalf("calls: %s", data)
	}
}

// With background work running, only the screen proves that the main prompt
// can take a turn. A draft, a working spinner or a screen without a readable
// box keeps the message queued and types nothing.
func TestAgyBackgroundStopWaitsWhenThePromptIsNotIdle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
	}{
		{"owner's draft", agyScreenDraft},
		{"working spinner", agyScreenWorking},
		{"stale hint while working", agyScreenStaleHintWorking},
		{"owner's draft above the subagent panel", agyDraftUnderPanel(t)},
		{"working footer above the subagent panel", agyFixture(t, "agy-subagents-working.ansi")},
		{"spinner above the box under the idle hint", agySpinnerUnderIdleHint(t)},
		{"no readable box", "agy is drawing\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startAgyInHerdr(t, true)
			r.hook(t, "SessionStart", false)
			r.hook(t, "Stop", false)
			r.adapter().refresh()
			r.setScreen(t, tc.screen)
			if res := r.deliver("m_wait", "must not be typed"); !res.Queued {
				t.Fatalf("delivery: %+v", res)
			}
			if data := r.typed(); data != "" {
				t.Fatalf("typed: %s", data)
			}
			if got := r.pending(); got != 1 {
				t.Fatalf("pending = %d, want 1", got)
			}
		})
	}
}

// A message that waited while the screen showed background work is typed on
// the next discovery pass once the prompt is empty, with no new hook.
func TestAgyBackgroundStopRefreshRetriesQueuedMessage(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", false)
	r.adapter().refresh()
	r.setScreen(t, agyScreenWorking)
	if res := r.deliver("m_retry", "after the subagents finish"); !res.Queued {
		t.Fatalf("delivery: %+v", res)
	}
	r.setScreen(t, agyScreenEmpty)
	eventually(t, "the next refresh types the message without a hook", func() bool {
		r.adapter().refresh()
		return strings.Contains(r.typed(), "\x1b[200~after the subagents finish") && r.pending() == 0
	})
}

// The discovery pass reads a pane's screen only for a session that has a
// queued message. A session with nothing waiting costs no screen read.
func TestAgyRefreshReadsScreensOnlyForQueuedMessages(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", false)
	r.adapter().refresh()
	if got := r.screenReads(); got != 0 {
		t.Fatalf("read %d screens with no queued message", got)
	}
	r.queueDirect("m_read", "queued body")
	eventually(t, "the queued message is typed", func() bool {
		r.adapter().refresh()
		return strings.Contains(r.typed(), "\x1b[200~queued body") && r.pending() == 0
	})
	if got := r.screenReads(); got == 0 {
		t.Fatal("no screen read for the queued message")
	}
}

// A message reaches agy as one paste and one Enter, so agy takes it as a
// single input event instead of redrawing for every character.
func TestAgyPanePastesOneMessage(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.adapter().refresh()
	if res := r.deliver("m_paste", "line one\nline two"); !typedOK(res) {
		t.Fatalf("delivery: %+v", res)
	}
	data := r.typed()
	if got := strings.Count(data, "pane send-text w1:p1 "); got != 1 {
		t.Fatalf("send-text calls = %d, want 1: %q", got, data)
	}
	if got := strings.Count(data, "pane send-keys w1:p1 enter"); got != 1 {
		t.Fatalf("enter calls = %d, want 1: %q", got, data)
	}
	if !strings.Contains(data, agyPasteStart+"line one\nline two") || !strings.Contains(data, agyPasteEnd) {
		t.Fatalf("not one bracketed paste: %q", data)
	}
}

func (r *agyHerdrRig) pending() int {
	a := r.adapter()
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending["main"])
}

// agyStatus is the status the daemon reports for the agy session "main".
func agyStatus(d *Daemon) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ls := d.sessions[key("agy", "main")]; ls != nil {
		return ls.info.Status
	}
	return ""
}

// An idle Antigravity session gets a message typed into its herdr pane only
// when that pane is in agent-net's own herdr. The owner's own herdr is
// read-only (decision 0154), so there the message waits for the next hook.
func TestAgyPeerIdleHerdrDelivery(t *testing.T) {
	for _, own := range []bool{true, false} {
		t.Run(map[bool]string{true: "agent-net's herdr", false: "the owner's herdr"}[own], func(t *testing.T) {
			r := startAgyInHerdr(t, own)
			r.hook(t, "SessionStart", true)
			r.hook(t, "Stop", true)
			r.adapter().refresh()
			res := r.deliver("m_1", "hello pane")
			if !own {
				if !res.Queued || r.typed() != "" {
					t.Fatalf("typed into the owner's herdr: %+v, sent %q", res, r.typed())
				}
				return
			}
			if !typedOK(res) {
				t.Fatalf("delivery: %+v", res)
			}
			if data := r.typed(); !strings.Contains(data, "pane send-text w1:p1 \x1b[200~hello pane") || !strings.Contains(data, "pane send-keys w1:p1 enter") {
				t.Fatalf("calls: %s", data)
			}
			res = r.deliver("m_control", "hello\x1b[31m")
			if !res.Queued {
				t.Fatalf("control characters must wait for a hook: %+v", res)
			}
		})
	}
}

// Typing a message starts a turn, so the session is no longer idle. A second
// message right after it waits for that turn's hook instead of being typed
// into the pane while agy reads the first.
func TestAgyIdleSessionTypesOneMessagePerTurn(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.settle(t)
	if res := r.deliver("m_1", "first message"); !typedOK(res) {
		t.Fatalf("first: %+v", res)
	}
	if res := r.deliver("m_2", "second message"); !res.Queued {
		t.Fatalf("second: %+v", res)
	}
	r.adapter().refresh()
	if data := r.typed(); !strings.Contains(data, "first message") || strings.Contains(data, "second message") {
		t.Fatalf("typed: %s", data)
	}
	eventually(t, "the second message is injected by the next PreInvocation hook", func() bool {
		b, _ := json.Marshal(r.hook(t, "PreInvocation", false))
		return strings.Contains(string(b), `"userMessage"`) && strings.Contains(string(b), "second message")
	})
}

// A message that waits for an idle session is typed on the next refresh when
// the session lives in agent-net's own herdr. In the owner's herdr it keeps
// waiting for a hook (decision 0154).
func TestAgyRefreshTypesQueuedMessageForIdleSession(t *testing.T) {
	for _, own := range []bool{true, false} {
		t.Run(map[bool]string{true: "agent-net's herdr", false: "the owner's herdr"}[own], func(t *testing.T) {
			r := startAgyInHerdr(t, own)
			r.hook(t, "SessionStart", false)
			r.adapter().refresh()
			if res := r.deliver("m_wait", "queued while unknown"); !res.Queued {
				t.Fatalf("not queued: %+v", res)
			}
			// The session becomes idle without a hook, as a resumed agy does.
			d := r.n.d
			d.mu.Lock()
			e := d.agyEvents["main"]
			e.Event, e.FullyIdle = "Stop", true
			d.agyEvents["main"] = e
			d.mu.Unlock()
			if !own {
				r.adapter().refresh()
				if r.typed() != "" || r.pending() != 1 {
					t.Fatalf("typed into the owner's herdr: sent %q, pending %d", r.typed(), r.pending())
				}
				return
			}
			// The daemon refreshes every 5 seconds; a busy machine can make one
			// process check miss, and the next refresh types it.
			eventually(t, "a refresh types the waiting message", func() bool {
				r.adapter().refresh()
				return strings.Contains(r.typed(), "pane send-text w1:p1 \x1b[200~queued while unknown") && r.pending() == 0
			})
			if d.st.isDelivered("m_wait") {
				t.Fatal("the typed message is recorded as delivered before its turn started")
			}
			r.hook(t, "PreInvocation", false)
			if !d.st.isDelivered("m_wait") {
				t.Fatal("the turn's hook did not record the typed message as delivered")
			}
		})
	}
}

func TestAgyPeerDeliveryStateEndToEnd(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	hook := func(ev string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": ev, "workspacePaths": []string{cwd}, "fullyIdle": true})
		out, err := n.d.antigravityHook(raw, cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	hook("SessionStart")
	hook("PreInvocation")
	a.refresh()
	var id string
	eventually(t, "agy registered", func() bool { id = n.d.SessionID("agy", "main"); return id != "" })
	fa := &fakeAdapter{harness: "fake"}
	sender := startNode(t, g, nodeOpts{adapter: fa})
	fa.setSessions(fakeSession("sender", "sender"))
	eventually(t, "sender registered", func() bool { return sender.d.SessionID("fake", "sender") != "" })
	sent, _, err := g.gw.Store().StoreMessage(protocol.MsgSend{Sender: sender.d.SessionID("fake", "sender"), Recipient: id, Body: "queued body", IdempotencyKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	n.d.onDeliver(context.Background(), sent)
	got, _, err := g.gw.Store().Message(sent.ID)
	if err != nil || got.State != protocol.StateDispatched || got.DeliveryDetail != "waiting for the session's next turn" {
		t.Fatalf("waiting: %+v %v", got, err)
	}
	if n.d.st.isDelivered(sent.ID) {
		t.Fatal("queued message was marked delivered")
	}
	// A duplicate gateway delivery can still hold the delivery intent. The
	// hook leaves the message queued in that case, for the next turn.
	eventually(t, "the stop hook receives the queued message", func() bool {
		out := hook("Stop")
		return out["decision"] == "continue" && strings.Contains(fmt.Sprint(out["reason"]), "queued body")
	})
	eventually(t, "delivered receipt", func() bool { m, _, _ := g.gw.Store().Message(sent.ID); return m.State == protocol.StateDelivered })
}

func TestAgyPeerEnterHerdrCases(t *testing.T) {
	herdr, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	bins["herdr"] = herdr
	cwd := t.TempDir()
	n, _, id := enterNode(t, g, "agy", protocol.SessionInfo{NativeID: "conversation-test", PID: 1, Cwd: cwd, Name: "agy-test"}, bins, nil)
	p := enterOfHerdr(t, n, id, fakeHerdrSocket(log))
	if p.OpenedHerdr || !reflect.DeepEqual(p.Argv, []string{bins["agy"], "--conversation", "conversation-test"}) {
		t.Fatalf("local herdr: %+v", p)
	}
	requireNoHerdrCalls(t, log)
	local := startNode(t, g, nodeOpts{cfg: func(c *Config) { c.HarnessPaths = map[string]string{"herdr": herdr} }})
	waitSessionOnGateway(t, local, id)
	p = enterOf(t, local, id, "")
	if !reflect.DeepEqual(p.Argv, []string{herdr, "--remote", remoteTarget(n.cfg.Hostname), "--session", "agent-net"}) {
		t.Fatalf("remote: %+v", p)
	}
}

func TestAgyPeerMCPDescendantAndSpoofedHook(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := exec.Command("bash", "-c", `exec -a agy bash -c 'cat <&3 & echo $!; wait' 3<&0`)
	cmd.Dir = cwd
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	eventually(t, "child has execed", func() bool { args := processArgs(child); return len(args) > 0 && filepath.Base(args[0]) == "cat" })
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{cwd}})
	if _, err = n.d.antigravityHook(raw, child); err != nil {
		t.Fatal(err)
	}
	a := n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	lc := &localConn{d: n.d}
	if _, err = lc.helloInteractiveAgy(helloParams{NativeID: "main"}, child); err != nil || lc.ls == nil {
		n.d.mu.Lock()
		e := n.d.agyEvents["main"]
		n.d.mu.Unlock()
		a.mu.Lock()
		peers := fmt.Sprint(a.peers)
		a.mu.Unlock()
		t.Fatalf("descendant not bound: %v, event=%+v parent=%v args=%v child=%d chain=%v peers=%s", err, e, cmd.Process.Pid, processArgs(cmd.Process.Pid), child, pidChain(child), peers)
	}
	if r := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: cmd.Process.Pid}, protocol.Message{ID: "m_1", Body: "private"}); !r.Queued {
		t.Fatalf("deliver: %+v", r)
	}
	raw, _ = json.Marshal(map[string]any{"conversationId": "main", "event": "Stop", "fullyIdle": true})
	answer, err := n.d.antigravityHook(raw, os.Getpid())
	if err != nil || len(answer) != 0 {
		t.Fatalf("foreign hook: %v %v", answer, err)
	}
	// The real Stop records the message within 500 ms (takePending). A slower
	// call leaves it queued, and the next Stop returns it.
	eventually(t, "the real Stop hook returns the private message", func() bool {
		answer, err = n.d.antigravityHook(raw, child)
		return err == nil && answer["decision"] == "continue"
	})
}

func TestAgyPeerHookKeepsOversizedQueueForNextInvocation(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	hook := func(ev string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": ev, "workspacePaths": []string{cwd}})
		out, err := n.d.antigravityHook(raw, cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	hook("SessionStart")
	hook("PreInvocation")
	a.refresh()
	for i := 0; i < 20; i++ {
		res := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: cmd.Process.Pid}, protocol.Message{ID: fmt.Sprintf("m_%d", i), Body: strings.Repeat("\x00", 60*1024)})
		if !res.Queued {
			t.Fatalf("queue %d: %+v", i, res)
		}
	}
	answer := hook("Stop")
	encoded, _ := json.Marshal(answer)
	if len(encoded) > 1<<20 {
		t.Fatalf("hook answer is %d bytes", len(encoded))
	}
	a.mu.Lock()
	remaining := len(a.pending["main"])
	a.mu.Unlock()
	if remaining == 0 {
		t.Fatal("all messages removed in one oversized answer")
	}
}

func TestAgyPeerDeliveryRecordFailureDoesNotReturnMessage(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	hook := func(event string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": event, "workspacePaths": []string{cwd}})
		out, err := n.d.antigravityHook(raw, cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	hook("SessionStart")
	a := n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	res := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: cmd.Process.Pid}, protocol.Message{ID: "m_no_record", Body: "keep queued"})
	if !res.Queued {
		t.Fatalf("not queued: %+v", res)
	}
	if _, err := n.d.st.db.Exec(`CREATE TRIGGER reject_hook_delivery BEFORE INSERT ON delivered BEGIN SELECT RAISE(FAIL, 'disk failure'); END`); err != nil {
		t.Fatal(err)
	}
	// The first turn also carries the session's charter, which is not a queued
	// message. The rule is about the message: it is not returned without a record.
	out, err := json.Marshal(hook("PreInvocation"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "keep queued") {
		t.Fatalf("hook returned a message without a durable record: %s", out)
	}
	a.mu.Lock()
	count := len(a.pending["main"])
	a.mu.Unlock()
	if count != 1 {
		t.Fatalf("pending messages = %d, want 1", count)
	}
}

func TestAgyPeerDeliveryHookWaitsForReplyWrite(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{cwd}})
	if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	a := n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	for _, fail := range []bool{false, true} {
		id := fmt.Sprintf("m_hook_%t", fail)
		res := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: cmd.Process.Pid}, protocol.Message{ID: id, Body: "hello"})
		if !res.Queued {
			t.Fatalf("not queued: %+v", res)
		}
		raw, _ = json.Marshal(map[string]any{"conversationId": "main", "event": "PreInvocation"})
		reply, err := n.d.prepareAntigravityHook(raw, cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if state := recordState(n.d, id); state != deliveryInjecting {
			t.Fatalf("before reply write = %q, want injecting", state)
		}
		client, hook := net.Pipe()
		want := deliveryDelivered
		if fail {
			hook.Close()
			want = deliveryUnconfirmed
		} else {
			go func() { bufio.NewReader(hook).ReadBytes('\n'); hook.Close() }()
		}
		conn := &localConn{c: client}
		conn.respond(json.RawMessage(`1`), reply, nil)
		client.Close()
		if state := recordState(n.d, id); state != want {
			t.Fatalf("after reply write = %q, want %q", state, want)
		}
	}
}

// A conversation that took the process of another one tells the gateway which,
// so it registers in that session's Agent. When several took the same pane in
// turn, the newest of them is the one it follows.
func TestAgyMarkReplacesNamesTheConversationItTookOver(t *testing.T) {
	at := time.Unix(1000, 0)
	events := map[string]antigravityEvent{
		"first":  {Time: at},
		"second": {Time: at.Add(time.Minute)},
	}
	current := []protocol.SessionInfo{{NativeID: "third"}, {NativeID: "other"}}
	agyMarkReplaces(current, map[string]string{"first": "third", "second": "third"}, events)
	if current[0].Replaces != "second" {
		t.Fatalf("the new conversation replaces %q, want the newest earlier one, second", current[0].Replaces)
	}
	if current[1].Replaces != "" {
		t.Fatalf("a conversation that took nothing over replaces %q", current[1].Replaces)
	}
}

func TestAgyArgsMatchesAntigravity(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"agy"}, true},
		{[]string{"/Users/test/.local/bin/agy", "-i", "hi"}, true},
		{[]string{"antigravity"}, true},
		{[]string{"/opt/antigravity/antigravity", "-i", "hi"}, true},
		{[]string{"node", "/path/to/agy"}, true},
		{[]string{"nodejs", "/path/to/antigravity"}, true},
		{[]string{"sh", "-c", "antigravity"}, false},
		{[]string{"antigravity-helper"}, false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := agyArgs(tc.args); got != tc.want {
			t.Errorf("agyArgs(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestAgyAncestorFindsAntigravity(t *testing.T) {
	oldArgs, oldParent := processArgs, processParentPID
	t.Cleanup(func() {
		processArgs, processParentPID = oldArgs, oldParent
	})
	args := map[int][]string{
		16354: {"agent-net", "hook", "antigravity", "SessionStart"},
		16343: {"antigravity", "-i", "hi"},
		16340: {"sh"},
		16334: {"-zsh"},
		1586:  {"herdr"},
	}
	parents := map[int]int{
		16354: 16343,
		16343: 16340,
		16340: 16334,
		16334: 1586,
		1586:  1,
	}
	processArgs = func(pid int) []string { return args[pid] }
	processParentPID = func(pid int) (int, error) {
		if p, ok := parents[pid]; ok {
			return p, nil
		}
		return 1, nil
	}
	if got := agyAncestor(16354); got != 16343 {
		t.Fatalf("agyAncestor(16354) = %d, want 16343", got)
	}
}

func TestAgyProcessFallbackMatchesAntigravityKernelName(t *testing.T) {
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}
	link := filepath.Join(t.TempDir(), "antigravity")
	if err := os.Symlink(sleepBin, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(link, "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if got := osProcessName(cmd.Process.Pid); got != "antigravity" {
		t.Skipf("OS reported kernel name %q instead of antigravity", got)
	}
	oldArgs := processArgs
	processArgs = func(int) []string { return nil }
	t.Cleanup(func() { processArgs = oldArgs })
	if !agyProcess(cmd.Process.Pid) {
		t.Fatalf("agyProcess(%d) = false for kernel name %q, want true", cmd.Process.Pid, osProcessName(cmd.Process.Pid))
	}
}
