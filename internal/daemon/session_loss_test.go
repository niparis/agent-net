package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

// A lasting Claude background session that leaves discovery writes one log
// line with what agent-net can still see: the process, its session file, the
// job state and Claude's background service. A second pass writes nothing more,
// and the removal carries a short reason for the session event.
func TestClaudeBackgroundSessionGoneLogsOnce(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "jobs", "aodvid1"), 0o700); err != nil {
		t.Fatal(err)
	}
	roster := filepath.Join(dir, "daemon", "roster.json")
	if err := os.MkdirAll(filepath.Dir(roster), 0o700); err != nil {
		t.Fatal(err)
	}
	// The service now runs 2.1.346 while the lost session started on 2.1.345.
	writeLossFile(t, roster, fmt.Sprintf(`{"supervisorPid":%d,"updatedAt":%d,"workers":{"other1":{"sessionId":"other","cliVersion":"2.1.346"}}}`,
		os.Getpid(), time.Now().UnixMilli()))
	// A pid that no process has, so the line reports the process gone.
	const pid = 999999
	const native = "10efb1b1-d0eb-4923-9ace-6b394583a9c6"
	writeLossFile(t, filepath.Join(sessions, fmt.Sprint(pid)+".json"), `{"pid":999999,"sessionId":"`+native+
		`","cwd":"/Users/n/code/aod","status":"idle","kind":"bg","version":"2.1.345","jobId":"aodvid1","updatedAt":1}`)
	writeLossFile(t, filepath.Join(dir, "jobs", "aodvid1", "state.json"), `{"state":"done"}`)

	removals := &removalLog{}
	logs := &syncBuffer{}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	sock := testsock.Path(t, "d.sock")
	t.Setenv("AGENT_NET_SOCKET", sock)
	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        sock,
		ClaudeSessionsDir: sessions,
		claudeRosterPath:  roster,
		Logger:            log.New(logs, "", 0),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch typ {
			case "session.upsert":
				return json.RawMessage(`{"session_id":"s_54699a7aebb740f2"}`), true, nil
			case "session.remove":
				removals.add(params.(protocol.SessionRemove))
				return nil, true, nil
			}
			return nil, false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)

	info := protocol.SessionInfo{Harness: "claude", NativeID: native, PID: pid, Cwd: "/Users/n/code/aod",
		Name: "AOD Video", Status: "idle", Mode: protocol.ModeBackground}
	d.SetSessions("claude", []protocol.SessionInfo{info})
	if id := d.SessionID("claude", native); id == "" {
		t.Fatal("the session was not registered")
	}

	d.SetSessions("claude", nil)
	eventually(t, "the loss line", func() bool {
		return len(logLinesWith(logs.String(), "claude.session.gone")) == 1
	})
	line := logLinesWith(logs.String(), "claude.session.gone")[0]
	for _, want := range []string{
		"session=s_54699a7aebb740f2", "native=" + native, "pid=999999", "process=gone",
		"file=present", "file_status=idle", "file_kind=bg", "file_version=2.1.345",
		"job=aodvid1", "job_state=done", "service=running", "file_version=2.1.345", "claude=2.1.345", "reason=",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the loss line has no %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "exit=") {
		t.Errorf("the loss line makes up an exit status the file does not name:\n%s", line)
	}
	eventually(t, "the session removal", func() bool { return len(removals.all()) == 1 })
	if !removals.all()[0].Gone {
		t.Error("the removal does not say the process is gone")
	}
	reason := removals.all()[0].Reason
	for _, want := range []string{"process gone", "session file present", "job done", "background service running", "Claude Code 2.1.345"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the removal reason has no %q: %q", want, reason)
		}
	}

	// The session is already out of the registry, so a later pass adds nothing.
	d.SetSessions("claude", nil)
	if got := len(logLinesWith(logs.String(), "claude.session.gone")); got != 1 {
		t.Fatalf("a later pass logged again: %d lines", got)
	}
	if got := len(removals.all()); got != 1 {
		t.Fatalf("a later pass removed the session again: %d removals", got)
	}
}

// Claude removes a session's file as the process ends, so a loss can be read
// while the process is still exiting. Its exit is what the gateway needs to
// resume the session, so the loss waits for it instead of reading it once.
func TestClaudeLostSessionWhoseProcessIsExitingIsGone(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	// The process is still running when the loss is read, and exits soon after.
	exiting := exec.Command("sleep", "0.3")
	if err := exiting.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exiting.Wait() })

	d := &Daemon{cfg: Config{ClaudeSessionsDir: sessions, claudeRosterPath: filepath.Join(dir, "roster.json")}}
	info := protocol.SessionInfo{Harness: "claude", NativeID: "10efb1b1-d0eb-4923-9ace-6b394583a9c6", PID: exiting.Process.Pid,
		Cwd: "/Users/n/code/aod", Mode: protocol.ModeBackground}
	reason, gone := d.lostSessionGone(info, "s_54699a7aebb740f2", "")
	if !gone {
		t.Fatalf("a process that exits just after its session file goes is not gone: %q", reason)
	}
}

// A lost session names the version it ran, taken from its own entry in Claude's
// roster, and never the version of another session that is still live. Its
// exit status is the one the job recorded.
func TestClaudeLostSessionKeepsItsOwnVersionAndExit(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "jobs", "gonejob"), 0o700); err != nil {
		t.Fatal(err)
	}
	roster := filepath.Join(dir, "daemon", "roster.json")
	if err := os.MkdirAll(filepath.Dir(roster), 0o700); err != nil {
		t.Fatal(err)
	}
	const lostNative = "10efb1b1-d0eb-4923-9ace-6b394583a9c6"
	const liveNative = "9a7ee04e-dc63-4f88-9819-ffc72c9028f4"
	// The lost session left the roster; the live one is still on 2.1.347.
	writeLossFile(t, roster, fmt.Sprintf(`{"updatedAt":%d,"workers":{"9a7ee04e":{"sessionId":%q,"cliVersion":"2.1.347"}}}`,
		time.Now().UnixMilli(), liveNative))
	writeLossFile(t, filepath.Join(sessions, "999999.json"), `{"pid":999999,"sessionId":"`+lostNative+
		`","cwd":"/work/aod","status":"idle","kind":"bg","version":"2.1.345","jobId":"gonejob"}`)
	writeLossFile(t, filepath.Join(dir, "jobs", "gonejob", "state.json"), `{"state":"failed","exitCode":7}`)

	removals := &removalLog{}
	logs := &syncBuffer{}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	sock := testsock.Path(t, "d.sock")
	t.Setenv("AGENT_NET_SOCKET", sock)
	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        sock,
		ClaudeSessionsDir: sessions,
		claudeRosterPath:  roster,
		Logger:            log.New(logs, "", 0),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch typ {
			case "session.upsert":
				in := params.(protocol.SessionUpsert).Session
				return json.RawMessage(fmt.Sprintf(`{"session_id":"s_%s"}`, in.NativeID[:8])), true, nil
			case "session.remove":
				removals.add(params.(protocol.SessionRemove))
				return nil, true, nil
			}
			return nil, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)

	lost := protocol.SessionInfo{Harness: "claude", NativeID: lostNative, PID: 999999, Cwd: "/work/aod",
		Name: "AOD Video", Status: "idle", Mode: protocol.ModeBackground}
	live := protocol.SessionInfo{Harness: "claude", NativeID: liveNative, PID: os.Getpid(), Cwd: "/work/live",
		Name: "Live", Status: "idle", Mode: protocol.ModeBackground}
	d.SetSessions("claude", []protocol.SessionInfo{lost, live})
	d.SetSessions("claude", []protocol.SessionInfo{live})
	eventually(t, "the loss line", func() bool {
		return len(logLinesWith(logs.String(), "claude.session.gone")) == 1
	})
	line := logLinesWith(logs.String(), "claude.session.gone")[0]
	if !strings.Contains(line, "native="+lostNative) {
		t.Fatalf("the loss line is not about the lost session:\n%s", line)
	}
	for _, want := range []string{"claude=2.1.345", "exit=7"} {
		if !strings.Contains(line, want) {
			t.Errorf("the loss line has no %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "claude=2.1.347") || strings.Contains(line, "exit=unknown") {
		t.Errorf("the loss line reports another session's facts:\n%s", line)
	}
	eventually(t, "the session removal", func() bool { return len(removals.all()) == 1 })
	if reason := removals.all()[0].Reason; !strings.Contains(reason, "Claude Code 2.1.345") {
		t.Errorf("the removal reason names another version: %q", reason)
	}

	// A session can leave discovery while its process lives, as on /clear. It
	// must not be resumed beside that process.
	d.SetSessions("claude", nil)
	eventually(t, "the second removal", func() bool { return len(removals.all()) == 2 })
	if removals.all()[1].Gone {
		t.Error("a session with a live process is reported gone")
	}
}

// Discovery does not wait for the forensic reads of a lost session. They run
// in the background, so a slow Claude roster does not hold the poll.
func TestSetSessionsDoesNotWaitForTheLossReport(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	roster := filepath.Join(dir, "daemon", "roster.json")
	if err := os.MkdirAll(filepath.Dir(roster), 0o700); err != nil {
		t.Fatal(err)
	}
	const native = "10efb1b1-d0eb-4923-9ace-6b394583a9c6"
	writeLossFile(t, filepath.Join(sessions, "999999.json"), `{"pid":999999,"sessionId":"`+native+
		`","cwd":"/work/aod","status":"idle","kind":"bg","jobId":"aodvid1"}`)
	started, release := make(chan struct{}), make(chan struct{})
	var startOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	sock := testsock.Path(t, "d.sock")
	t.Setenv("AGENT_NET_SOCKET", sock)
	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        sock,
		ClaudeSessionsDir: sessions,
		claudeRosterPath:  roster,
		TempFolders:       []string{},
		readClaudeRosterFile: func(string) ([]byte, error) {
			startOnce.Do(func() { close(started) })
			<-release
			return nil, os.ErrNotExist
		},
		testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == "session.upsert" {
				return json.RawMessage(`{"session_id":"s_54699a7aebb740f2"}`), true, nil
			}
			return nil, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	info := protocol.SessionInfo{Harness: "claude", NativeID: native, PID: 999999, Cwd: "/work/aod",
		Name: "AOD Video", Status: "idle", Mode: protocol.ModeBackground}
	d.SetSessions("claude", []protocol.SessionInfo{info})
	done := make(chan struct{})
	go func() {
		d.SetSessions("claude", nil)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the loss report never read the roster")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SetSessions waited for the forensic read of a lost session")
	}
	releaseOnce.Do(func() { close(release) })
}

// A worker or a foreground session that goes away is not a lasting background
// session, so it is not reported as one.
func TestClaudeWorkerGoneIsNotLogged(t *testing.T) {
	logs := &syncBuffer{}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	sock := testsock.Path(t, "d.sock")
	t.Setenv("AGENT_NET_SOCKET", sock)
	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        sock,
		ClaudeSessionsDir: filepath.Join(t.TempDir(), "sessions"),
		Logger:            log.New(logs, "", 0),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == "session.upsert" {
				return json.RawMessage(`{"session_id":"s_54699a7aebb740f3"}`), true, nil
			}
			return nil, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	infos := []protocol.SessionInfo{
		{Harness: "claude", NativeID: "worker-1", PID: 999998, Cwd: "/w", Mode: protocol.ModeBackground,
			Worker: &protocol.WorkerInfo{ID: "w_1"}},
		{Harness: "claude", NativeID: "terminal-1", PID: 999997, Cwd: "/w", Mode: protocol.ModeForeground},
		{Harness: "claude", NativeID: "stopped-1", PID: 999996, Cwd: "/w", Mode: protocol.ModeBackground},
	}
	d.SetSessions("claude", infos)
	// The owner or the CTO stopped this one through agent-net: its cause is
	// known, so it is not an unexplained loss.
	d.mu.Lock()
	stopped := d.sessions[key("claude", "stopped-1")]
	d.mu.Unlock()
	if stopped == nil {
		t.Fatal("the owner-stopped session was not registered")
	}
	d.markOwnerStop(stopped, true)
	d.SetSessions("claude", nil)
	if lines := logLinesWith(logs.String(), "claude.session.gone"); len(lines) != 0 {
		t.Fatalf("a worker, foreground or owner-stopped session was reported as a lasting background loss:\n%s", strings.Join(lines, "\n"))
	}
}

// removalLog records the removals the daemon sends, across the background
// loss report and the test.
type removalLog struct {
	mu   sync.Mutex
	list []protocol.SessionRemove
}

func (r *removalLog) add(remove protocol.SessionRemove) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, remove)
}

func (r *removalLog) all() []protocol.SessionRemove {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.SessionRemove(nil), r.list...)
}

// logLinesWith returns the lines of text that contain field.
func logLinesWith(text, field string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, field) {
			out = append(out, line)
		}
	}
	return out
}

func writeLossFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A lasting background Claude session that disappears while a second upsert
// (for example the MCP hello push) is in flight must wait for that upsert to
// finish before sending session.remove, and send only one removal with Gone
// set. Otherwise the delayed upsert lands after session.remove(Gone: true),
// marks the session online again, makes wakeClaude refuse with "not an offline
// local Claude owner session", and pushSessionMode follows with a bare removal
// that drops Gone.
func TestLostSessionWaitsForInFlightUpsert(t *testing.T) {
	const native = "lost-upsert-race-1"
	const sid = "s_lost_race_1"
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	sock := testsock.Path(t, "d.sock")
	t.Setenv("AGENT_NET_SOCKET", sock)

	var mu sync.Mutex
	var events []string
	var removes []protocol.SessionRemove
	upserts := 0
	upsert2Started := make(chan struct{})
	releaseUpsert2 := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseUpsert2) }) })
	removeSeen := make(chan struct{})
	var removeOnce sync.Once

	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        sock,
		ClaudeSessionsDir: filepath.Join(t.TempDir(), "sessions"),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch typ {
			case "session.upsert":
				mu.Lock()
				upserts++
				n := upserts
				mu.Unlock()
				if n == 2 {
					close(upsert2Started)
					<-releaseUpsert2
					mu.Lock()
					events = append(events, "upsert2")
					mu.Unlock()
				}
				return json.RawMessage(`{"session_id":"` + sid + `"}`), true, nil
			case "session.remove":
				mu.Lock()
				events = append(events, "remove")
				removes = append(removes, params.(protocol.SessionRemove))
				mu.Unlock()
				removeOnce.Do(func() { close(removeSeen) })
				return nil, true, nil
			}
			return nil, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)

	info := protocol.SessionInfo{Harness: "claude", NativeID: native, PID: 999999, Cwd: "/work/shop",
		Name: "shop", Status: "idle", Mode: protocol.ModeBackground}
	d.SetSessions("claude", []protocol.SessionInfo{info})
	d.mu.Lock()
	ls := d.sessions[key("claude", native)]
	d.mu.Unlock()
	if ls == nil {
		t.Fatal("the session was not registered")
	}

	pushDone := make(chan struct{})
	go func() {
		d.pushSession(ls)
		close(pushDone)
	}()
	select {
	case <-upsert2Started:
	case <-time.After(2 * time.Second):
		t.Fatal("the second upsert did not start")
	}

	// Discovery drops the dead session while the second upsert is still in flight.
	d.SetSessions("claude", nil)
	select {
	case <-removeSeen:
		releaseOnce.Do(func() { close(releaseUpsert2) })
		<-pushDone
		t.Fatal("session.remove ran before the in-flight upsert finished")
	case <-time.After(150 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(releaseUpsert2) })
	select {
	case <-pushDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the second upsert did not finish")
	}
	select {
	case <-removeSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("session.remove was never sent after the in-flight upsert finished")
	}
	d.Stop()

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	gotRemoves := append([]protocol.SessionRemove(nil), removes...)
	mu.Unlock()
	if len(gotEvents) != 2 || gotEvents[0] != "upsert2" || gotEvents[1] != "remove" {
		t.Fatalf("gateway call order = %v, want [upsert2 remove]", gotEvents)
	}
	if len(gotRemoves) != 1 || gotRemoves[0].SessionID != sid || !gotRemoves[0].Gone {
		t.Fatalf("removes = %+v, want one removal for %s with Gone=true", gotRemoves, sid)
	}
}
