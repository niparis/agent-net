package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

// restartableDaemon is a fake daemon socket that can go down, as it does for
// an upgrade, and come back at the same path. It answers test_slot with the
// answers function and records every request it gets.
type restartableDaemon struct {
	t       *testing.T
	sock    string
	answers func(protocol.TestSlotRequest) protocol.TestSlotResult

	mu    sync.Mutex
	ln    net.Listener
	conns []net.Conn
	slots []protocol.TestSlotRequest
	runs  []protocol.TestRun
}

func newRestartableDaemon(t *testing.T, answers func(protocol.TestSlotRequest) protocol.TestSlotResult) *restartableDaemon {
	t.Helper()
	testsock.Skip(t)
	d := &restartableDaemon{t: t, sock: testsock.Path(t, "daemon.sock"), answers: answers}
	t.Setenv("AGENT_NET_SOCKET", d.sock)
	d.up()
	t.Cleanup(d.down)
	return d
}

func (d *restartableDaemon) up() {
	d.t.Helper()
	ln, err := net.Listen("unix", d.sock)
	if err != nil {
		d.t.Fatal(err)
	}
	d.mu.Lock()
	d.ln = ln
	d.mu.Unlock()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			d.conns = append(d.conns, c)
			d.mu.Unlock()
			go d.serve(c)
		}
	}()
}

// down stops the daemon: the listener and every connection close.
func (d *restartableDaemon) down() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ln != nil {
		d.ln.Close()
		d.ln = nil
	}
	for _, c := range d.conns {
		c.Close()
	}
	d.conns = nil
	os.Remove(d.sock)
}

func (d *restartableDaemon) serve(c net.Conn) {
	sc := bufio.NewScanner(c)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			return
		}
		var result any = map[string]any{}
		switch req.Method {
		case protocol.OpTestSlot:
			var p protocol.TestSlotRequest
			_ = json.Unmarshal(req.Params, &p)
			d.mu.Lock()
			d.slots = append(d.slots, p)
			d.mu.Unlock()
			result = d.answers(p)
		case protocol.OpTestRun:
			var r protocol.TestRun
			_ = json.Unmarshal(req.Params, &r)
			d.mu.Lock()
			d.runs = append(d.runs, r)
			d.mu.Unlock()
			result = protocol.TestRunResult{Recorded: true}
		}
		line, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		c.Write(append(line, '\n'))
	}
}

func (d *restartableDaemon) slotRequests() []protocol.TestSlotRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]protocol.TestSlotRequest(nil), d.slots...)
}

func (d *restartableDaemon) recorded() []protocol.TestRun {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]protocol.TestRun(nil), d.runs...)
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func fastRedial(t *testing.T) {
	t.Helper()
	oldPoll, oldEvery := testSlotPoll, daemonRedialEvery
	testSlotPoll, daemonRedialEvery = 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { testSlotPoll, daemonRedialEvery = oldPoll, oldEvery })
}

// A daemon restart (an upgrade) must not cost the merger its suite. The suite
// is the test-run's own child, so it keeps running; test-run must hold the
// slot again on the new daemon and record the finished run there.
func TestTestRunSurvivesADaemonRestartWhileTheSuiteRuns(t *testing.T) {
	fastRedial(t)
	d := newRestartableDaemon(t, func(p protocol.TestSlotRequest) protocol.TestSlotResult {
		return protocol.TestSlotResult{Admitted: true, Parallel: 2, Hostname: "box", TimeoutSeconds: 60, Class: p.Class}
	})
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	script := `touch "$1"; while [ ! -f "$2" ]; do sleep 0.05; done`

	done := make(chan error, 1)
	go func() {
		done <- cmdTestRun(context.Background(), []string{"--", "sh", "-c", script, "sh", started, release})
	}()
	waitUntil(t, "the suite to start", func() bool { _, err := os.Stat(started); return err == nil })

	d.down() // the upgrade stops the daemon while the suite runs
	time.Sleep(200 * time.Millisecond)
	d.up()
	waitUntil(t, "test-run to ask the new daemon for its slot back", func() bool { return len(d.slotRequests()) >= 2 })
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the suite ended with %v, want success", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("test-run did not finish")
	}
	slots := d.slotRequests()
	if last := slots[len(slots)-1]; !last.Resume || last.Parallel != 2 {
		t.Fatalf("the new daemon was asked %+v, want a resume of the 2-core slot", last)
	}
	if runs := d.recorded(); len(runs) != 1 || runs[0].ExitCode != 0 {
		t.Fatalf("the new daemon recorded %+v, want the one finished run", runs)
	}
}

// A suite that waits in the queue when the daemon restarts asks again on the
// new daemon, and then runs. It does not give up with a connection error.
func TestTestRunQueuedAcrossADaemonRestartStillRuns(t *testing.T) {
	fastRedial(t)
	var mu sync.Mutex
	asked := 0
	d := newRestartableDaemon(t, func(p protocol.TestSlotRequest) protocol.TestSlotResult {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if asked == 1 {
			return protocol.TestSlotResult{Position: 1, Hostname: "box", Reason: "a test suite runs on box"}
		}
		return protocol.TestSlotResult{Admitted: true, Parallel: 1, Hostname: "box", TimeoutSeconds: 60}
	})
	ran := filepath.Join(t.TempDir(), "ran")

	done := make(chan error, 1)
	go func() {
		done <- cmdTestRun(context.Background(), []string{"--", "sh", "-c", `touch "$1"`, "sh", ran})
	}()
	waitUntil(t, "the first slot request", func() bool { return len(d.slotRequests()) >= 1 })
	d.down()
	time.Sleep(200 * time.Millisecond)
	d.up()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("test-run ended with %v, want the suite to run", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("test-run did not finish")
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("the suite did not run after the daemon came back")
	}
}
