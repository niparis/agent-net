package daemon

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/repoinfo"
)

// testRunDaemon holds sessions whose harness is this test process, as one
// OpenCode service holds many, and a slot another suite has, so every test-run
// that asks is queued.
func testRunDaemon(sessions ...*localSession) *Daemon {
	d := &Daemon{cfg: Config{Hostname: "test-host"}, repo: repoinfo.New(),
		sessions: map[string]*localSession{}, workers: map[string]*worker{}}
	for _, ls := range sessions {
		d.sessions[ls.sessionID] = ls
	}
	d.testSlot = &testSlotState{conn: &localConn{d: d}, parallel: 1}
	return d
}

func sharedSession(id, cwd string) *localSession {
	return &localSession{sessionID: id, info: protocol.SessionInfo{PID: os.Getpid(), Name: id, Cwd: cwd}}
}

// queueTestRun asks for the slot as the test-run process pid does from cwd.
func queueTestRun(d *Daemon, pid int, cwd string) {
	d.acquireTestSlot(context.Background(), &localConn{d: d, peerPID: pid}, cwd)
}

// A stop that is refused leaves the session running, so its suite must run on.
func TestSessionStopWorkerDoesNotEndTestRun(t *testing.T) {
	ls := sharedSession("s_worker", "/work/a")
	ls.info.Worker = &protocol.WorkerInfo{ID: "w_1"}
	d := testRunDaemon(ls)
	run, _ := startSleeper(t)
	queueTestRun(d, run, "/work/a")

	if _, err := d.sessionStopLocal(context.Background(), "s_worker"); err == nil || !strings.Contains(err.Error(), "worker_stop") {
		t.Fatalf("stop of a worker: %v", err)
	}
	if _, live := procToken(run); !live {
		t.Fatal("the refused stop ended the worker's test-run")
	}
}

// Sessions of one shared server have one PID. A stop ends only the suite of the
// stopped session, and a suite that no folder ties to one session stays.
func TestEndTestRunsOfSharedPIDNoCollateralKill(t *testing.T) {
	d := testRunDaemon(sharedSession("s_a", "/work/a"), sharedSession("s_b", "/work/b"))
	runA, _ := startSleeper(t)
	runB, _ := startSleeper(t)
	unknown, _ := startSleeper(t)
	queueTestRun(d, runA, "/work/a/sub")
	queueTestRun(d, runB, "/work/b")
	queueTestRun(d, unknown, "/elsewhere")

	queued := d.testSlotUsage().Queued
	if len(queued) != 3 || queued[0].SessionID != "s_a" || queued[1].SessionID != "s_b" || queued[2].SessionID != "" {
		t.Fatalf("queue owners: %+v", queued)
	}
	d.endTestRunsOf(context.Background(), "s_a")
	if _, live := procToken(runA); live {
		t.Error("the stopped session's test-run still runs")
	}
	for name, pid := range map[string]int{"another session's": runB, "an unowned": unknown} {
		if _, live := procToken(pid); !live {
			t.Errorf("%s test-run was ended", name)
		}
	}
}

// A test-run that leads its process group takes the group with it, and two
// runs of one session are ended at once, not one grace period after the other.
func TestEndTestRunsOfSignalsGroupLeaderAndParallel(t *testing.T) {
	d := testRunDaemon(sharedSession("s_a", "/work/a"))
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	// On SIGTERM each run leaves only after the other was signalled too.
	script := `trap ': > "$1.term"; while [ ! -e "$2.term" ]; do sleep 0.02; done; : > "$1.clean"; exit 0' TERM
sleep 60 & echo $! > "$1.child"
: > "$1.ready"
wait`
	for _, p := range [][2]string{{one, two}, {two, one}} {
		cmd := exec.Command("sh", "-c", script, "sh", p[0], p[1])
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		eventually(t, "the run's trap is set", func() bool { _, err := os.Stat(p[0] + ".ready"); return err == nil })
		queueTestRun(d, cmd.Process.Pid, "/work/a")
	}

	d.endTestRunsOf(context.Background(), "s_a")
	for _, run := range []string{one, two} {
		if _, err := os.Stat(run + ".clean"); err != nil {
			t.Errorf("%s was not ended together with the other run: %v", filepath.Base(run), err)
		}
		var child int
		readRecord(t, dir, filepath.Base(run)+".child", &child)
		eventually(t, "the suite in the run's group ends", func() bool { _, live := procToken(child); return !live })
	}
}

// A suite can ask before its session has a gateway ID. The stop still ends it.
func TestSessionStopEndsTestRunAskedBeforeRegistration(t *testing.T) {
	dir := t.TempDir()
	harness := exec.Command("sh", "-c", `sleep 60 & echo $! > "$1.tmp"; mv "$1.tmp" "$1"; wait`, "sh", filepath.Join(dir, "run"))
	harness.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := harness.Start(); err != nil {
		t.Fatal(err)
	}
	go harness.Wait()
	t.Cleanup(func() { syscall.Kill(-harness.Process.Pid, syscall.SIGKILL) })
	eventually(t, "the run starts", func() bool { _, err := os.Stat(filepath.Join(dir, "run")); return err == nil })
	var run int
	readRecord(t, dir, "run", &run)
	token, _ := procToken(harness.Process.Pid)
	ls := &localSession{stopToken: token, info: protocol.SessionInfo{Harness: "codex", PID: harness.Process.Pid}}
	d := testRunDaemon(ls)
	queueTestRun(d, run, "")
	d.mu.Lock()
	ls.sessionID = "s_late"
	d.mu.Unlock()

	if _, err := d.sessionStopLocal(context.Background(), "s_late"); err != nil {
		t.Fatal(err)
	}
	if _, live := procToken(run); live {
		t.Fatal("the stopped session's test-run still runs")
	}
}

// A request that is still being served when its client leaves must not take the
// slot or a place in the queue: nothing would ever free it.
func TestTestSlotClosedConnDoesNotLeakSlot(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	queued := func() int {
		w.d.tmu.Lock()
		defer w.d.tmu.Unlock()
		return len(w.d.testWait)
	}
	pipe, _ := net.Pipe()
	lc := &localConn{d: w.d, c: pipe, closed: make(chan struct{})}

	// Admission waits for qmu, between the two looks at the slot.
	w.d.qmu.Lock()
	answer := make(chan protocol.TestSlotResult, 1)
	go func() { answer <- w.d.acquireTestSlot(context.Background(), lc, "") }()
	eventually(t, "the request is queued", func() bool { return queued() == 1 })
	lc.close()
	w.d.releaseTestSlot(lc)
	w.d.qmu.Unlock()
	if r := <-answer; r.Admitted || testSlotHeld(w.d) || queued() != 0 {
		t.Fatalf("request in flight: %+v held=%v queued=%d", r, testSlotHeld(w.d), queued())
	}
	if r := w.d.acquireTestSlot(context.Background(), lc, ""); r.Admitted || testSlotHeld(w.d) || queued() != 0 {
		t.Fatalf("request after the close: %+v held=%v queued=%d", r, testSlotHeld(w.d), queued())
	}

	// So the close must be visible before the slot is released.
	a := cliClient(t, w.node)
	if r := acquireTestSlot(t, a, ""); !r.Admitted {
		t.Fatalf("acquire: %+v", r)
	}
	w.d.tmu.Lock()
	served := w.d.testSlot.conn
	defer w.d.tmu.Unlock()
	a.c.Close()
	eventually(t, "the connection closes while the release waits", served.isClosed)
}
