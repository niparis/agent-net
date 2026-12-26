package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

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
