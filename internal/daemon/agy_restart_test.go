package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// sendAgyHook sends one agy hook event for the conversation "main" from pid.
func sendAgyHook(t *testing.T, d *Daemon, pid int, cwd, event string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": event, "workspacePaths": []string{cwd}, "fullyIdle": event == "Stop"})
	if _, err := d.antigravityHook(raw, pid); err != nil {
		t.Fatal(err)
	}
}

// agySessionID waits for d to register "main" with the gateway, without a
// manual refresh, and returns its gateway session ID.
func agySessionID(t *testing.T, d *Daemon) string {
	t.Helper()
	var id string
	eventually(t, "agy main session registered", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		if ls := d.sessions[key("agy", "main")]; ls != nil {
			id = ls.sessionID
		}
		return id != ""
	})
	return id
}

// agyAnnounce binds an MCP connection from pid and runs a call that needs a
// bound session.
func agyAnnounce(d *Daemon, pid int) error {
	lc := &localConn{d: d}
	if _, err := lc.helloInteractiveAgy(helloParams{NativeID: "main"}, pid); err != nil {
		return err
	}
	_, err := lc.dispatch(context.Background(), "announce", json.RawMessage(`{"task":"check the restart"}`))
	return err
}

// newOfflineDaemon makes a daemon that is not started, so it needs no socket
// or gateway. restart makes a new one on the same state folder.
func newOfflineDaemon(t *testing.T) (d *Daemon, restart func() *Daemon) {
	t.Helper()
	state := t.TempDir()
	cfg := Config{StateDir: state, SocketPath: filepath.Join(state, "unused.sock")}
	open := func() *Daemon {
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Stop)
		return d
	}
	d = open()
	return d, func() *Daemon {
		d.Stop()
		d = open()
		return d
	}
}

func TestAgyMainSessionSurvivesDaemonRestart(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	sendAgyHook(t, n.d, cmd.Process.Pid, cwd, "SessionStart")
	before := agySessionID(t, n.d)
	if err := agyAnnounce(n.d, cmd.Process.Pid); err != nil {
		t.Fatalf("bound call before restart: %v", err)
	}
	n.restart()
	if after := agySessionID(t, n.d); after != before {
		t.Fatalf("session ID changed across restart: %s, then %s", before, after)
	}
	if err := agyAnnounce(n.d, cmd.Process.Pid); err != nil {
		t.Fatalf("bound call after restart: %v", err)
	}
}

func TestAgyMainSessionEndedBeforeRestartIsNotRestored(t *testing.T) {
	d, restart := newOfflineDaemon(t)
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	sendAgyHook(t, d, cmd.Process.Pid, cwd, "SessionStart")
	d.adapters["agy"].(*agyAdapter).refresh()
	if rows, err := d.st.agyMains(); err != nil || len(rows) != 1 {
		t.Fatalf("saved before restart: %+v %v", rows, err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	d = restart()
	rows, err := d.st.agyMains()
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	_, kept := d.agyEvents["main"]
	d.mu.Unlock()
	if len(rows) != 0 || kept {
		t.Fatalf("ended agy session restored: rows=%+v in memory=%v", rows, kept)
	}
}

// A session that began before the plugin was enabled, or before this daemon
// knew it, reports PreInvocation first.
func TestAgyPreInvocationRegistersUnknownSession(t *testing.T) {
	d, _ := newOfflineDaemon(t)
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	sendAgyHook(t, d, cmd.Process.Pid, cwd, "PreInvocation")
	a := d.adapters["agy"].(*agyAdapter)
	a.refresh()
	if !a.has("main", cmd.Process.Pid) {
		t.Fatal("PreInvocation from a live agy did not register it")
	}
	lc := &localConn{d: d}
	if _, err := lc.helloInteractiveAgy(helloParams{NativeID: "main"}, cmd.Process.Pid); err != nil || lc.ls == nil {
		t.Fatalf("MCP not bound: %v", err)
	}
	rows, err := d.st.agyMains()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ConversationID != "main" || rows[0].PID != cmd.Process.Pid {
		t.Fatalf("saved: %+v", rows)
	}
}

// agy does not repeat a hook after a daemon restart, so the daemon keeps the
// last one. An idle session in agent-net's herdr gets its message typed at
// once instead of waiting for the owner to type.
func TestAgyIdleSessionTypedIntoAfterRestart(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.adapter().refresh()
	r.n.restart()
	eventually(t, "the restored session is idle", func() bool { return agyStatus(r.n.d) == "idle" })
	r.settle(t)
	if res := r.deliver("m_after", "after the restart"); !typedOK(res) {
		t.Fatalf("delivery after restart: %+v", res)
	}
	if !strings.Contains(r.typed(), "pane send-text w1:p1 \x1b[200~after the restart") {
		t.Fatalf("typed: %s", r.typed())
	}
}

// A Stop with fullyIdle false is an idle main prompt with background work. A
// message typed into it starts a turn. Both states survive a restart: the idle
// prompt stays idle, and the typed turn stays busy so a second message waits.
func TestAgyBackgroundStopAcrossRestart(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", false)
	r.adapter().refresh()
	r.n.restart()
	eventually(t, "the restored background stop is idle", func() bool { return agyStatus(r.n.d) == "idle" })
	r.settle(t)
	if res := r.deliver("m_after_bg", "after the restart"); !typedOK(res) {
		t.Fatalf("delivery after restart: %+v", res)
	}
	r.adapter().refresh()
	r.n.restart()
	eventually(t, "the typed turn is busy", func() bool { return agyStatus(r.n.d) == "busy" })
	r.settle(t)
	if res := r.deliver("m_during_turn", "during that turn"); !res.Queued {
		t.Fatalf("delivery during the typed turn: %+v", res)
	}
}

// A session in a turn when the daemon restarts is still busy after it. Its
// message waits for the turn's Stop hook and is never typed into the pane.
func TestAgyBusySessionStaysBusyAcrossRestart(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "PreInvocation", false)
	r.adapter().refresh()
	r.n.restart()
	eventually(t, "the restored session is busy", func() bool { return agyStatus(r.n.d) == "busy" })
	r.settle(t)
	if res := r.deliver("m_busy", "during the turn"); !res.Queued {
		t.Fatalf("delivery to a busy session: %+v", res)
	}
	r.adapter().refresh()
	if out := r.hook(t, "Stop", true); out["decision"] != "continue" || !strings.Contains(fmt.Sprint(out["reason"]), "during the turn") {
		t.Fatalf("stop: %#v", out)
	}
	if r.typed() != "" {
		t.Fatalf("typed into a busy session: %s", r.typed())
	}
}

// fakeResumedAgy runs a process named agy with the arguments of a resume,
// agy --conversation <native>, that reads its standard input.
func fakeResumedAgy(t *testing.T, cwd, native string, env []string) *exec.Cmd {
	t.Helper()
	return fakeArgsAgy(t, cwd, env, "--conversation", native)
}

// fakeArgsAgy runs a process named agy whose command line carries args, that
// reads its standard input.
func fakeArgsAgy(t *testing.T, cwd string, env []string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"-c", `exec -a agy "$1" -c 'cat; :' "${@:2}"`, "bash", fakeAgyExecutable(t)}, args...)...)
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
	return cmd
}

// agy --conversation sends no hook until its first prompt (seen on agy
// 1.5.18). The daemon finds the resumed agy in the pane it opened and
// registers it as idle, so a message reaches it without the owner typing.
func TestAgyResumedSessionIsIdleWithoutHook(t *testing.T) {
	herdr, log := fakeOpenHerdr(t)
	dir := filepath.Dir(log)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	native := "21111111-2222-4333-8444-555555555555"
	id, err := g.gw.Store().UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "agy", NativeID: native, Cwd: repo, Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"], "--conversation", native)
	if envData := string(mustRead(t, paneEnvFile(t, log))); !strings.Contains(envData, "export "+protocol.SessionEnv+"="+r.ID) {
		t.Fatalf("pane environment does not carry %s=%s: %q", protocol.SessionEnv, r.ID, envData)
	}
	// agy now runs in the opened pane w1:p1 of agent-net's herdr.
	own := strings.TrimSpace(string(mustRead(t, filepath.Join(dir, "own-socket"))))
	env := []string{"HERDR_ENV=1", "HERDR_PANE_ID=w1:p1", "HERDR_SOCKET_PATH=" + own, "HERDR_BIN_PATH=" + herdr, protocol.SessionEnv + "=" + r.ID}
	cmd := fakeResumedAgy(t, repo, native, env)
	fakeProcessEnviron(t, cmd.Process.Pid, env)
	info := fmt.Sprintf(`{"result":{"process_info":{"shell_pid":11,"foreground_processes":[{"pid":%d}]}}}`, cmd.Process.Pid)
	if err := os.WriteFile(filepath.Join(dir, "info"), []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
	// The resumed agy's agent-net mcp sends start_ref in hello with no hook.
	lc := &localConn{d: n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: repo, StartRef: r.ID}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the resume finishes", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("resume: %+v", r)
		}
		return r.Status == "started"
	})
	n.d.mu.Lock()
	status := ""
	if ls := n.d.sessions[key("agy", native)]; ls != nil {
		status = ls.info.Status
	}
	n.d.mu.Unlock()
	if status != "idle" {
		t.Fatalf("resumed session status %q, want idle", status)
	}
	a := n.d.adapters["agy"].(*agyAdapter)
	res := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: native, PID: cmd.Process.Pid}, protocol.Message{ID: "m_resumed", Body: "hello resumed"})
	if !typedOK(res) {
		t.Fatalf("delivery to the resumed session: %+v", res)
	}
	if calls := string(mustRead(t, log)); !strings.Contains(calls, "pane send-text w1:p1 \x1b[200~hello resumed") {
		t.Fatalf("not typed into the pane: %s", calls)
	}
}

// A daemon.db from before the last hook was kept upgrades in place. Its rows
// keep their session and come back with no hook, as before.
func TestAgyMainsTableUpgradesWithHookColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "daemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE agy_main_sessions (
	conversation_id TEXT PRIMARY KEY, pid INTEGER NOT NULL, process_start TEXT NOT NULL,
	workspace_paths TEXT NOT NULL CHECK(json_valid(workspace_paths)), start_ref TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL);
INSERT INTO agy_main_sessions VALUES('main', 42, 'start', '["/work"]', '', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openState(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	rows, err := st.agyMains()
	if err != nil || len(rows) != 1 || rows[0].PID != 42 || rows[0].Event != "" || rows[0].FullyIdle {
		t.Fatalf("old row after upgrade: %+v %v", rows, err)
	}
	rows[0].Event, rows[0].FullyIdle = "Stop", true
	if err := st.saveAgyMain(rows[0]); err != nil {
		t.Fatal(err)
	}
	if rows, err = st.agyMains(); err != nil || len(rows) != 1 || rows[0].Event != "Stop" || !rows[0].FullyIdle {
		t.Fatalf("saved hook state: %+v %v", rows, err)
	}
}
