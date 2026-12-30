package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker's caller is the session that started it, or the session that
// replaced it, or while that one is gone, a live session of its Agent (decision
// 0148 gives the same rule to delivery steps). These tests run the real gateway
// and a real machine. They put sessions into Agents with the owner's
// session_agent_set, as a person does.

// agentsSet puts each session into its Agent, as the owner does.
func agentsSet(t *testing.T, g *testGateway, w *workerNode, agents map[string]string) {
	t.Helper()
	made := map[string]bool{}
	for session, agent := range agents {
		if !made[agent] {
			if err := g.gw.Store().AddNode(agent, "owner"); err != nil {
				t.Fatal(err)
			}
			made[agent] = true
		}
		if _, err := w.cli.call("session_agent_set", map[string]string{"session_id": session, "agent": agent}); err != nil {
			t.Fatalf("session_agent_set %s: %v", agent, err)
		}
	}
}

// sessionOffline waits until the gateway sees the session offline.
func sessionOffline(t *testing.T, g *testGateway, session string) {
	t.Helper()
	eventually(t, "the session is offline", func() bool {
		a, ok, _ := g.gw.Store().Agent(session)
		return ok && !a.Online
	})
}

// ownerCheckedAfter reports whether the daemon has checked the worker's owner
// since when. A worker that is gone reports false.
func ownerCheckedAfter(d *Daemon, session string, when time.Time) bool {
	w := d.workerBySession(session)
	if w == nil {
		return false
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	return w.ownerChecked.After(when)
}

// The caller went offline, and a live session of its Agent stands for it. The
// worker runs on past the owner grace. When that session goes too, the worker
// ends as owner_gone after the grace.
func TestWorkerKeepsRunningWhileAnAgentMateOfItsCallerIsLive(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.OwnerGrace = 500 * time.Millisecond
	w := startWorkerNode(t, g, set, func(c *Config) {
		c.Workers.Tick = 25 * time.Millisecond
		c.testStartBudget = shortSet.StartTimeout
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	caller, callerID := helloPi(t, w.node, "caller-pi", "/work/caller", true)
	mate, mateID := helloPi(t, w.node, "mate-pi", "/work/mate", true)
	agentsSet(t, g, w, map[string]string{callerID: "alpha", mateID: "alpha"})
	res := mustWorker(t, caller.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: protocol.IsolationNone}))
	rec := readFake(t, repo)

	caller.c.Close()
	gone := time.Now()
	sessionOffline(t, g, callerID)
	eventually(t, "the daemon checks the owner after the grace", func() bool {
		return w.d.workerCount() == 0 || ownerCheckedAfter(w.d, res.SessionID, gone.Add(2*set.OwnerGrace))
	})
	if w.d.workerCount() != 1 || !alive(rec.Pid) {
		t.Fatal("the worker ended while a live session of its caller's agent was there")
	}

	mate.c.Close()
	w.workerStopped(t, g, protocol.StopOwnerGone)
	eventually(t, "the process is gone", func() bool { return !alive(rec.Pid) })
}

// The caller was replaced by a live session on another machine. The worker
// follows the replacement, so it keeps running while the replaced session is
// offline.
func TestWorkerKeepsRunningWhenItsCallerWasReplacedOnAnotherMachine(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.OwnerGrace = time.Second
	w := startWorkerNode(t, g, set, func(c *Config) {
		c.Workers.Tick = 25 * time.Millisecond
		c.testStartBudget = shortSet.StartTimeout
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	caller, callerID := helloPi(t, w.node, "caller-pi", "/work/caller", true)
	res := mustWorker(t, caller.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: protocol.IsolationNone}))
	rec := readFake(t, repo)

	st := g.gw.Store()
	caller.c.Close()
	sessionOffline(t, g, callerID)
	elsewhere, _, err := st.CreateNode("elsewhere", "linux")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := st.UpsertSession(elsewhere, protocol.SessionInfo{Harness: "claude", NativeID: "caller-new", Repo: protocol.RepoInfo{Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := st.ReplaceSessionForOwner(callerID, fresh, "owner"); err != nil || !res.Moved {
		t.Fatalf("owner replace across machines: %+v %v", res, err)
	}
	gone := time.Now()
	eventually(t, "the daemon checks the owner after the grace", func() bool {
		return w.d.workerCount() == 0 || ownerCheckedAfter(w.d, res.SessionID, gone.Add(2*set.OwnerGrace))
	})
	if w.d.workerCount() != 1 || !alive(rec.Pid) {
		t.Fatal("the worker ended although its caller was replaced by a live session")
	}
}

// The caller's agent-mate continues an ended worker once the caller is gone.
// A second session of the agent is refused while the caller is live, and so is
// a session of another agent.
func TestAgentMateContinuesAnEndedWorkerWhenItsCallerIsGone(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	caller, callerID := helloPi(t, w.node, "caller-pi", "/work/caller", true)
	mate, mateID := helloPi(t, w.node, "mate-pi", "/work/mate", true)
	stranger, strangerID := helloPi(t, w.node, "stranger-pi", "/work/stranger", true)
	agentsSet(t, g, w, map[string]string{callerID: "alpha", mateID: "alpha", strangerID: "beta"})
	old := mustWorker(t, caller.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:edit FAKE:handback add work.txt", Isolation: protocol.IsolationWorktree}))
	w.workerStopped(t, g, protocol.StopHandback)
	eventually(t, "the worker has ended", func() bool { return w.d.workerCount() == 0 })
	cont := protocol.WorkerStartRequest{Continue: old.SessionID, Task: "then add tests"}

	if _, err := mate.call("worker_start", cont); err == nil || !strings.Contains(err.Error(), "only the session that started") {
		t.Fatalf("the agent-mate continued the worker while its caller was live: %v", err)
	}
	caller.c.Close()
	sessionOffline(t, g, callerID)
	if _, err := stranger.call("worker_start", cont); err == nil || !strings.Contains(err.Error(), "only the session that started") {
		t.Fatalf("a session of another agent continued the worker: %v", err)
	}
	raw, err := mate.call("worker_start", cont)
	if err != nil {
		t.Fatalf("a live session of the caller's agent could not continue the worker: %v", err)
	}
	var res protocol.WorkerStartAnswer
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" || res.SessionID == old.SessionID {
		t.Fatalf("continue made no new worker: %s %v", raw, err)
	}
	// The continued worker belongs to the agent-mate that continued it.
	eventually(t, "the continued worker names the agent-mate as its caller", func() bool {
		a, ok, _ := g.gw.Store().Agent(res.SessionID)
		return ok && a.Worker != nil && a.Worker.Owner == mateID
	})
}

// The caller's agent-mate sends a message to an ended worker. The worker starts
// again, and the agent-mate becomes its owner.
func TestAgentMateStartsAnEndedWorkerAgainWhenItsCallerIsGone(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	caller, callerID := helloPi(t, w.node, "caller-pi", "/work/caller", true)
	mate, mateID := helloPi(t, w.node, "mate-pi", "/work/mate", true)
	agentsSet(t, g, w, map[string]string{callerID: "alpha", mateID: "alpha"})
	res := mustWorker(t, caller.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:handback first", Isolation: protocol.IsolationNone}))
	rec := readFake(t, repo)
	eventually(t, "the worker ends after its hand-back", func() bool {
		return w.d.workerCount() == 0 && !alive(rec.Pid)
	})

	caller.c.Close()
	sessionOffline(t, g, callerID)
	if _, err := mate.call("send", map[string]any{"to": res.SessionID, "body": "one more thing"}); err != nil {
		t.Fatalf("a live session of the caller's agent could not start the worker again: %v", err)
	}
	eventually(t, "the worker runs again", func() bool { return w.d.workerCount() == 1 })
	eventually(t, "the gateway names the agent-mate as the owner", func() bool {
		a, ok, _ := g.gw.Store().Agent(res.SessionID)
		return ok && a.Worker != nil && a.Worker.Owner == mateID
	})
	rows, err := w.d.st.workers()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.SessionID == res.SessionID && row.Owner != mateID {
			t.Fatalf("the machine still names %q as the owner: %+v", row.Owner, row)
		}
	}
}

// The caller was replaced across machines, and the worker's machine got no
// message since. The replacement continues the worker, and the machine accepts
// it as the caller the gateway names.
func TestReplacementAcrossMachinesContinuesAWorkerItsMachineNeverHeard(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	caller, callerID := helloPi(t, w.node, "caller-pi", "/work/caller", true)
	old := mustWorker(t, caller.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:edit FAKE:handback add work.txt", Isolation: protocol.IsolationWorktree}))
	w.workerStopped(t, g, protocol.StopHandback)
	eventually(t, "the worker has ended", func() bool { return w.d.workerCount() == 0 })

	caller.c.Close()
	sessionOffline(t, g, callerID)
	// The replacement runs on a third machine. Its daemon asks for the continue,
	// and the worker's machine (w) never hears of the replace.
	e := startNode(t, g, nodeOpts{})
	st := g.gw.Store()
	fresh, err := st.UpsertSession(e.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "caller-new", Repo: protocol.RepoInfo{Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := st.ReplaceSessionForOwner(callerID, fresh, "owner"); err != nil || !res.Moved {
		t.Fatalf("owner replace across machines: %+v %v", res, err)
	}

	raw, err := e.d.call(context.Background(), "worker.start", protocol.WorkerStartFrame{Owner: fresh,
		WorkerStartRequest: protocol.WorkerStartRequest{Continue: old.SessionID, Task: "then add tests"}})
	if err != nil {
		t.Fatalf("the replacement could not continue the worker its machine never heard of: %v", err)
	}
	var res protocol.WorkerStartAnswer
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
		t.Fatalf("continue answer: %s %v", raw, err)
	}
}
