package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// testAgyProcesses keeps agy discovery to the fake processes of this test
// binary, so no test registers an agy that runs on the machine.
func testAgyProcesses() []int {
	var out []int
	for _, pid := range osProcessList() {
		// parentPID, not pidChain: tests swap processParentPID while daemons run.
		for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
			parent, err := parentPID(p)
			if err != nil {
				break
			}
			if parent == os.Getpid() {
				out = append(out, pid)
				break
			}
			p = parent
		}
	}
	return out
}

// awayFor runs one pass while the folder of dir's processes reads as another
// one, so the pass skips them though they still run.
func awayFor(t *testing.T, dir string, pass func()) {
	t.Helper()
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	pass()
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
}

func agySubdir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// forgetAgyMains deletes the saved rows, as an older daemon did after a pass
// that skipped a live agy.
func forgetAgyMains(t *testing.T, stateDir string) {
	t.Helper()
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if _, err := st.db.Exec(`DELETE FROM agy_main_sessions`); err != nil {
		t.Fatal(err)
	}
}

func agyEventPID(d *Daemon, id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.agyEvents[id].PID
}

func TestAgySkippedPassKeepsTheSavedRowUntilTheProcessEnds(t *testing.T) {
	d, restart := newOfflineDaemon(t)
	cwd := agySubdir(t)
	cmd := fakeInteractiveAgy(t, cwd, nil)
	sendAgyHook(t, d, cmd.Process.Pid, cwd, "SessionStart")
	a := d.adapters["agy"].(*agyAdapter)
	a.refresh()
	awayFor(t, cwd, func() {
		a.refresh()
		if a.has("main", cmd.Process.Pid) {
			t.Fatal("the pass did not skip the process")
		}
	})
	d = restart()
	a = d.adapters["agy"].(*agyAdapter)
	a.refresh()
	if !a.has("main", cmd.Process.Pid) {
		t.Fatal("a skipped pass lost the session across a restart")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	a.refresh()
	if rows, err := d.st.agyMains(); err != nil || len(rows) != 0 {
		t.Fatalf("row of a dead process: %+v %v", rows, err)
	}
}

// The main waits on a native subagent and fires no hook. A restart must not
// take it offline.
func TestAgyMainWaitingOnASubagentStaysOnlineAcrossRestart(t *testing.T) {
	r := startAgySubagentRig(t)
	r.cwd = agySubdir(t)
	r.cmd = fakeInteractiveAgy(t, r.cwd, nil)
	r.row(t, "parent", "", 0)
	r.row(t, "child", "parent", 1)
	r.hook(t, "parent", "SessionStart")
	r.hook(t, "parent", "PreInvocation")
	r.hook(t, "child", "SessionStart")
	sid := ""
	eventually(t, "the main is registered", func() bool { sid = r.n.d.SessionID("agy", "parent"); return sid != "" })
	awayFor(t, r.cwd, r.pass)
	r.n.restart()
	eventually(t, "the main is online again with no hook", func() bool {
		return r.n.d.SessionID("agy", "parent") == sid && r.view(t, sid).Online
	})
}

func TestAgyStartedSessionRegistersWithoutASavedRow(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeArgsAgy(t, cwd, nil, "--settings", agySettingsPath(n.d.cfg.StateDir, "start_d5ce35d8"), "-i", "the task")
	sendAgyHook(t, n.d, cmd.Process.Pid, cwd, "SessionStart")
	before := agySessionID(t, n.d)
	n.restartWith(func() { forgetAgyMains(t, n.cfg.StateDir) }, true)
	if after := agySessionID(t, n.d); after != before {
		t.Fatalf("session ID changed: %s, then %s", before, after)
	}
	if pid := agyEventPID(n.d, "main"); pid != cmd.Process.Pid {
		t.Fatalf("registered process %d, want %d", pid, cmd.Process.Pid)
	}
}

func TestAgyResumedProcessRegistersWithoutAHook(t *testing.T) {
	if len(osProcessList()) == 0 {
		t.Skip("process listing is unavailable in this sandbox")
	}
	d, _ := newOfflineDaemon(t)
	cmd := fakeArgsAgy(t, t.TempDir(), nil, "--conversation", "resumed")
	a := d.adapters["agy"].(*agyAdapter)
	a.refresh()
	if !a.has("resumed", cmd.Process.Pid) {
		t.Fatal("an agy that names its conversation was not registered")
	}
}

func TestAgyProcessWithNoCertainConversationIsNotRegistered(t *testing.T) {
	d, _ := newOfflineDaemon(t)
	cwd := t.TempDir()
	fakeArgsAgy(t, cwd, nil, "--settings", agySettingsPath(d.cfg.StateDir, "start_unknown"), "-i", "hello")
	fakeArgsAgy(t, cwd, nil, "--conversation", "twice")
	fakeArgsAgy(t, cwd, nil, "--conversation", "twice")
	fakeArgsAgy(t, cwd, nil, "--conversation", "headless", "-p=")
	d.adapters["agy"].(*agyAdapter).refresh()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.agyEvents) != 0 {
		t.Fatalf("guessed: %+v", d.agyEvents)
	}
}

func TestAgySubagentHookBringsItsParentBackAndKeepsTheSeat(t *testing.T) {
	r := startAgySubagentRig(t)
	r.row(t, "parent", "", 0)
	r.hook(t, "parent", "SessionStart")
	sid := ""
	eventually(t, "the main is registered", func() bool { sid = r.n.d.SessionID("agy", "parent"); return sid != "" })
	waitGraphCutover(t, r.g)
	before, _, err := r.g.gw.Store().Agent(sid)
	if err != nil {
		t.Fatal(err)
	}
	lead := protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "agent", ID: before.AgentID}, Lead: &protocol.GraphRef{Kind: "session", ID: sid}}
	if err := r.g.gw.Store().SetLead(lead, "owner", false); err != nil {
		t.Fatal(err)
	}
	r.n.restartWith(func() { forgetAgyMains(t, r.n.cfg.StateDir) }, true)
	r.a = r.n.d.adapters["agy"].(*agyAdapter)
	r.row(t, "child", "parent", 1)
	r.hook(t, "child", "PreInvocation")
	eventually(t, "the parent is online", func() bool {
		r.pass()
		return r.n.d.SessionID("agy", "parent") == sid && r.view(t, sid).Online
	})
	if v := r.view(t, sid); v.AgentLeadSession != sid || r.registered("child") {
		t.Fatalf("the subagent took a place: seat %q, child %q", v.AgentLeadSession, r.n.d.SessionID("agy", "child"))
	}
}

// A subagent of a conversation the process has left says nothing about which
// conversation the pane shows.
func TestAgySubagentHookDoesNotTakeTheProcessFromAnotherMain(t *testing.T) {
	r := startAgySubagentRig(t)
	r.row(t, "shown", "", 0)
	r.row(t, "left", "", 0)
	r.row(t, "child", "left", 1)
	r.hook(t, "shown", "SessionStart")
	r.hook(t, "child", "PreInvocation")
	r.pass()
	if !r.a.has("shown", r.cmd.Process.Pid) || r.a.has("left", r.cmd.Process.Pid) || agyEventPID(r.n.d, "left") != 0 {
		t.Fatal("a subagent hook moved the process to its parent")
	}
}

func TestAgyTwoProcessesOnOneConversation(t *testing.T) {
	r := startAgyInHerdr(t, true)
	env := []string{"HERDR_ENV=1", "HERDR_PANE_ID=w1:p2", "HERDR_SOCKET_PATH=" + r.f.sock, "HERDR_BIN_PATH=" + r.f.bin}
	second := fakeInteractiveAgy(t, r.cwd, env)
	fakeProcessEnviron(t, second.Process.Pid, env)
	r.f.panes(t, `{"pane_id":"w1:p1"},{"pane_id":"w1:p2"}`)
	r.f.holds(t, "w1:p2", second.Process.Pid)
	first, other := r.cmd.Process.Pid, second.Process.Pid
	hook := func(pid int, event string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": event, "workspacePaths": []string{r.cwd}, "fullyIdle": true})
		out, err := r.n.d.antigravityHook(raw, pid)
		if err != nil {
			t.Fatal(err)
		}
		r.adapter().refresh()
		return out
	}
	sid := ""
	sendsTo := func(pid int, pane, id string) {
		t.Helper()
		res := r.adapter().Deliver(t.Context(), protocol.SessionInfo{NativeID: "main", PID: pid}, protocol.Message{ID: id, Body: id})
		if !typedOK(res) || !strings.Contains(r.typed(), "pane send-text "+pane+" \x1b[200~"+id) {
			t.Fatalf("delivery of %s: %+v, typed %q", id, res, r.typed())
		}
	}
	view := func() protocol.AgentView {
		t.Helper()
		list, err := r.g.gw.Store().Agents(protocol.QueryAgents{Harness: "agy"})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range list {
			if v.SessionID == sid {
				return v
			}
		}
		return protocol.AgentView{}
	}
	hook(first, "SessionStart")
	eventually(t, "registered", func() bool { sid = r.n.d.SessionID("agy", "main"); return sid != "" })
	hook(first, "Stop")
	hook(other, "Stop")
	sendsTo(other, "w1:p2", "m_second")
	eventually(t, "the view shows both processes", func() bool {
		v := view()
		return v.Online && v.PID == other && strings.Contains(v.Warning, itoa(first)) && strings.Contains(v.Warning, itoa(other))
	})
	hook(first, "Stop")
	sendsTo(first, "w1:p1", "m_first")
	hook(other, "Stop")
	_ = second.Process.Kill()
	_ = second.Wait()
	eventually(t, "the session stays with the process that runs", func() bool {
		r.adapter().refresh()
		v := view()
		return v.Online && v.PID == first && v.Warning == ""
	})
}

// The owner opens a conversation in a second agy whose folder read fails. A
// failed read refuses nothing, so its hook still takes the conversation over.
func TestAgySecondProcessTakesOverWhenItsFolderReadFails(t *testing.T) {
	d, _ := newOfflineDaemon(t)
	cwd := agySubdir(t)
	first := fakeInteractiveAgy(t, cwd, nil)
	second := fakeInteractiveAgy(t, cwd, nil)
	sendAgyHook(t, d, first.Process.Pid, cwd, "SessionStart")
	setAgyFolderRead(t, func(int) string { return "" })
	sendAgyHook(t, d, second.Process.Pid, cwd, "Stop")
	if pid := agyEventPID(d, "main"); pid != second.Process.Pid {
		t.Fatalf("recorded process %d, want the second one %d", pid, second.Process.Pid)
	}
}

// The discovery pass can see a resumed agy before the resume does. The resume
// knows the prompt is free, so the session must not wait for the screen to say
// so.
func TestAgyResumeKeepsItsIdleStateWhenDiscoveryCameFirst(t *testing.T) {
	if len(osProcessList()) == 0 {
		t.Skip("process listing is unavailable in this sandbox")
	}
	d, _ := newOfflineDaemon(t)
	cwd := t.TempDir()
	cmd := fakeResumedAgy(t, cwd, "resumed", nil)
	d.adapters["agy"].(*agyAdapter).refresh()
	// It returns as soon as it finds the process.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	d.seedResumedAgy(ctx, herdrOpenedPane{}, protocol.StartedSession{NativeID: "resumed", Path: cwd})
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.agyEvents["resumed"]; e.PID != cmd.Process.Pid || !e.FullyIdle {
		t.Fatalf("after the resume: %+v", e)
	}
}

// A start record goes once its process is gone and no saved row names its
// conversation.
func TestAgyStartRecordGoesWithItsProcess(t *testing.T) {
	d, _ := newOfflineDaemon(t)
	cwd := t.TempDir()
	started := fakeArgsAgy(t, cwd, nil, "--settings", agySettingsPath(d.cfg.StateDir, "start_gone"), "-i", "hello")
	again := fakeArgsAgy(t, cwd, nil, "--conversation", "main")
	a := d.adapters["agy"].(*agyAdapter)
	record := func() string {
		t.Helper()
		id, err := d.st.agyStartConversation("start_gone")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	sendAgyHook(t, d, started.Process.Pid, cwd, "SessionStart")
	a.refresh()
	sendAgyHook(t, d, again.Process.Pid, cwd, "Stop")
	_ = started.Process.Kill()
	_ = started.Wait()
	a.refresh()
	if record() != "main" {
		t.Fatal("dropped while a saved row names the conversation")
	}
	_ = again.Process.Kill()
	_ = again.Wait()
	a.refresh()
	if id := record(); id != "" {
		t.Fatalf("record of a gone process: %q", id)
	}
}
