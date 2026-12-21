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

// ---- a hand-back ends the worker, and the owner's next message resumes it ----

// A worker ends when it hands back, like a Claude Code subagent. Its process is
// gone, the notice says so, and the worker leaves the list. The owner's next
// message starts the same harness session again, and it answers.
func TestHandbackEndsTheWorkerAndOwnerFollowUpResumesIt(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	rec := readFake(t, repo)
	first := w.waitNotice(t, 1)[0]
	if !strings.Contains(first.Body, "status: done") || !strings.Contains(first.Body, "ended after its hand-back") {
		t.Errorf("the notice does not say the worker ended:\n%s", first.Body)
	}
	if strings.Contains(first.Body, "not read by the worker") {
		t.Errorf("a hand-back with nothing queued names a retired message:\n%s", first.Body)
	}
	eventually(t, "the worker ends after its hand-back", func() bool {
		return w.d.workerCount() == 0 && !alive(rec.Pid) && len(w.workers(t)) == 0
	})
	if len(w.logs.lines("worker.stopped", "reason=handback", "ended_after_handback=1")) != 1 {
		t.Errorf("no end-after-hand-back log line: %v", w.logs.lines("worker.stopped"))
	}
	eventually(t, "the ended worker record is reported", func() bool {
		rows, _ := w.d.st.workers()
		return len(rows) == 1 && rows[0].Resumable && rows[0].Reported
	})
	if rows, _ := w.d.st.workers(); len(rows) != 1 || !rows[0].Resumable || !rows[0].Reported {
		t.Fatalf("the ended worker record: %+v", rows)
	}

	// The owner's follow-up starts the same session (same native ID) again.
	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"}), &sent)
	if r := w.replyTo(t, owner, sent.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Errorf("follow-up reply: %+v", r)
	}
	var rec2 fakeOCRecord
	eventually(t, "a new worker process for the same session", func() bool {
		raw, err := os.ReadFile(filepath.Join(repo, "fake-opencode.json"))
		rec2 = fakeOCRecord{}
		return err == nil && json.Unmarshal(raw, &rec2) == nil && rec2.Pid != 0 && rec2.Pid != rec.Pid
	})
	if rec2.SessionID != rec.SessionID {
		t.Errorf("the follow-up started session %q, not %q", rec2.SessionID, rec.SessionID)
	}
	if len(w.logs.lines("worker.resumed", "session="+res.SessionID)) != 1 {
		t.Errorf("no worker.resumed line: %v", w.logs.lines("worker.resumed"))
	}
	eventually(t, "the resumed worker is listed", func() bool {
		workers := w.workers(t)
		return len(workers) == 1 && workers[0].SessionID == res.SessionID
	})
}

// A message that reached the daemon while the turn still ran waits in the
// worker's own turn queue. The hand-back retires it: it is marked delivered,
// and it does not start a turn. A message sent after the hand-back starts the
// worker again.
func TestOpenCodeWorkerQueuedDeliveryAfterHandback(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:wait-handback", Isolation: protocol.IsolationNone})
	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "FAKE:queued-handback"}), &sent)
	eventually(t, "second message queued", func() bool {
		worker := w.d.workerBySession(res.SessionID)
		if worker == nil {
			return false
		}
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		return len(worker.turnQueue) == 1
	})
	if w.d.st.isDelivered(sent.Message.ID) {
		t.Fatal("in-memory queued turn counted as delivered")
	}
	if err := os.WriteFile(filepath.Join(repo, "fake-opencode-finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first := w.replyTo(t, owner, res.Task.ID)
	if !strings.Contains(first.Body, "first report") || !strings.Contains(first.Body, "ended after its hand-back") {
		t.Fatalf("first report: %s", first.Body)
	}
	if !strings.Contains(first.Body, "not read by the worker (sent before its hand-back): "+sent.Message.ID+"; send it again to continue the worker") {
		t.Fatalf("the notice does not name the retired message %s:\n%s", sent.Message.ID, first.Body)
	}
	eventually(t, "worker ends with the waiting notification retired", func() bool {
		return w.d.workerCount() == 0 && w.d.st.isDelivered(sent.Message.ID)
	})
	if len(w.logs.lines("worker.message_retired", "message="+sent.Message.ID)) != 1 {
		t.Errorf("the queued message was not retired: %v", w.logs.lines("worker.message_retired"))
	}
	var followup protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"}), &followup)
	if r := w.replyTo(t, owner, followup.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Fatalf("follow-up: %+v", r)
	}
}

// A Pi worker cannot be started again: Pi's rpc mode has no resume, so the
// owner gets that reason, and no process is started.
func TestPiWorkerCannotBeResumed(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startPiNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "openai/gpt-4.1-nano", Project: "shop", Harness: "pi", Isolation: protocol.IsolationWorktree,
		Task: "FAKE:wait-handback"})
	// Hold the fake's hand-back until its record has been read. Otherwise the
	// clean worktree, including the ignored record, can disappear first.
	rec := readPi(t, res.Worktree)
	if err := os.WriteFile(filepath.Join(res.Worktree, "fake-opencode-finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.waitNotice(t, 1)
	eventually(t, "the Pi worker ends after its hand-back", func() bool { return !alive(rec.Pid) && w.d.workerCount() == 0 })

	_, err := w.cli.call("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "and again"})
	if err == nil || !strings.Contains(err.Error(), "cannot be started again") || !strings.Contains(err.Error(), "Pi's rpc mode") {
		t.Fatalf("a Pi worker was resumed, or the reason is unclear: %v", err)
	}
	eventually(t, "restart refusal notice", func() bool {
		for _, m := range w.messagesOf(t, w.ownerID()) {
			if m.To == w.ownerID() && strings.Contains(m.Body, "cannot be started again") && strings.Contains(m.Body, "and again") {
				return true
			}
		}
		return false
	})
	if w.d.workerCount() != 0 {
		t.Error("a Pi worker was started again")
	}
}

// A send queued while disconnected still reports a restart refusal.
func TestQueuedWorkerResumeRefusalNotifiesSender(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startPiNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "openai/gpt-4.1-nano", Project: "shop", Harness: "pi", Isolation: protocol.IsolationWorktree, Task: "FAKE:handback say ok"})
	w.waitNotice(t, 1)
	eventually(t, "worker ended", func() bool { return w.d.workerCount() == 0 })
	p := protocol.MsgSend{Sender: w.ownerID(), Recipient: res.SessionID, Body: "queued follow-up", IdempotencyKey: "k_queued"}
	raw, _ := json.Marshal(p)
	if err := w.d.st.enqueue(raw); err != nil {
		t.Fatal(err)
	}
	w.d.flushOutbox(context.Background())
	eventually(t, "queued restart refusal notice", func() bool {
		for _, m := range w.messagesOf(t, w.ownerID()) {
			if m.To == w.ownerID() && strings.Contains(m.Body, "cannot be started again") && strings.Contains(m.Body, "queued follow-up") {
				return true
			}
		}
		return false
	})
	if n := w.d.st.outboxLen(); n != 0 {
		t.Fatalf("outbox has %d messages", n)
	}
}

// Only the session that started a worker can start it again.
func TestNonOwnerCannotResumeAWorker(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:handback done"})
	rec := readFake(t, repo)
	w.waitNotice(t, 1)
	eventually(t, "the worker ends", func() bool { return w.d.workerCount() == 0 && !alive(rec.Pid) })

	stranger, _ := helloPi(t, w.node, "pi-stranger", "/work/x", true)
	_, err := stranger.call("send", map[string]any{"to": res.SessionID, "body": "hello"})
	if err == nil || !strings.Contains(err.Error(), "only the session that started it") {
		t.Fatalf("a stranger started the worker again: %v", err)
	}
	if w.d.workerCount() != 0 {
		t.Error("a worker was started again")
	}
	rec2 := readFake(t, repo)
	if rec2.Pid != rec.Pid {
		t.Errorf("a new worker process was started: %+v", rec2)
	}
}

// A session that was a worker must not be registered by the plugin of another
// OpenCode server (for example the user's shared service, which sees the
// worker's session in the shared data folder). The daemon keeps the worker's
// record after its hand-back, and refuses a hello for that native session from
// any process that is not the worker's own private server.
func TestPluginMayNotRegisterAWorkersSession(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	owner := w.ownerID()
	at := time.Now().Add(-time.Minute)
	rows := []workerRow{
		{ID: "w_ended", Harness: "opencode", Project: "shop", Path: "/work/shop", Owner: owner,
			NativeID: "ses_worker_ended", SessionID: "s_worker_ended", StartedAt: at, LastActive: at,
			EndedReason: protocol.StopHandback, Resumable: true, Reported: true},
		{ID: "w_stopped", Harness: "opencode", Project: "shop", Path: "/work/shop", Owner: owner,
			NativeID: "ses_worker_stopped", SessionID: "s_worker_stopped", StartedAt: at, LastActive: at,
			EndedReason: protocol.StopRequested},
	}
	for _, r := range rows {
		if err := w.d.st.saveWorker(r); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range rows {
		lc := dialLocal(t, w.node.sock)
		_, err := lc.call("hello", map[string]any{"client": "opencode", "harness": "opencode",
			"native_id": r.NativeID, "cwd": "/work/shop", "status": "idle"})
		if err == nil || !strings.Contains(err.Error(), "belongs to a worker started by this daemon") {
			t.Errorf("the plugin registered worker session %s (%s): %v", r.NativeID, r.EndedReason, err)
		}
	}
}

// ---- ended workers leave the list ----

// A worker that the machine says it does not run leaves the gateway's list at
// once, instead of staying as an online worker.
func TestWorkerUnknownToItsMachineLeavesTheList(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	owner := w.ownerID()
	// A record the gateway thinks is a running worker on this machine, while
	// the daemon has no such worker.
	info := protocol.SessionInfo{Harness: "claude", NativeID: "ses_stale", Cwd: "/work/stale", Name: "stale worker",
		Status: "idle", Delivery: "native-claude", Mode: protocol.ModeBackground,
		Worker: &protocol.WorkerInfo{ID: "w_stale", Owner: owner, Project: "shop", StartedAt: time.Now().Unix()}}
	id, err := g.gw.Store().UpsertSession(w.d.NodeID(), info)
	if err != nil {
		t.Fatal(err)
	}
	if ws := w.workers(t); len(ws) != 1 || ws[0].SessionID != id {
		t.Fatalf("the stale worker is not listed first: %+v", ws)
	}
	// A stop is final: the machine answers ok for a worker it does not run.
	raw, err := w.cli.call("worker_stop", map[string]any{"session": id})
	if err != nil {
		t.Fatalf("stopping a worker the machine does not run: %v", err)
	}
	var res protocol.WorkerStopResult
	if err := json.Unmarshal(raw, &res); err != nil || !res.Stopped {
		t.Fatalf("stop answer %s: %v", raw, err)
	}
	eventually(t, "the stale worker leaves the list", func() bool { return len(w.workers(t)) == 0 })
}

// A worker record that is offline and older than the longest run time is
// cleaned when the daemon starts, so it does not stay listed for weeks.
func TestLeftoverWorkerRecordIsCleanedAtStart(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	// The record is added while the daemon is stopped: a running daemon cleans
	// at its first connect, which can come before the check on a slow machine.
	owner := w.ownerID()
	w.d.Stop()
	id := addLeftoverWorkerOf(t, g, w, owner, "claude", "ses_leftover", 6*time.Hour)
	if _, ok, _ := g.gw.Store().Agent(id); !ok {
		t.Fatal("the leftover record is not there")
	}

	w.node.restart()
	w.cli = cliClient(t, w.node)
	eventually(t, "the leftover worker record is cleaned at start", func() bool {
		_, ok, _ := g.gw.Store().Agent(id)
		return !ok
	})
	if len(w.workers(t)) != 0 {
		t.Errorf("the leftover is still listed: %+v", w.workers(t))
	}
}

// The same cleanup runs periodically, so a record that goes stale while the
// daemon runs does not stay either.
func TestLeftoverWorkerRecordIsCleanedPeriodically(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Cleanup = 100 * time.Millisecond
	w := startWorkerNode(t, g, set, nil)
	id := addLeftoverWorker(t, g, w, "opencode", "ses_stale", 5*time.Hour)
	eventually(t, "the leftover worker record is cleaned periodically", func() bool {
		_, ok, _ := g.gw.Store().Agent(id)
		return !ok
	})
}

// addLeftoverWorker puts a worker session of this machine in the gateway, as
// an older agent-net left it: offline, and started age ago.
func addLeftoverWorker(t *testing.T, g *testGateway, w *workerNode, harness, native string, age time.Duration) string {
	t.Helper()
	return addLeftoverWorkerOf(t, g, w, w.ownerID(), harness, native, age)
}

func addLeftoverWorkerOf(t *testing.T, g *testGateway, w *workerNode, owner, harness, native string, age time.Duration) string {
	t.Helper()
	info := protocol.SessionInfo{Harness: harness, NativeID: native, Cwd: "/work/old", Name: "old worker",
		Status: "idle", Delivery: "native-" + harness, Mode: protocol.ModeBackground,
		Worker: &protocol.WorkerInfo{ID: "w_old", Owner: owner, Project: "shop",
			StartedAt: time.Now().Add(-age).Unix()}}
	id, err := g.gw.Store().UpsertSession(w.d.NodeID(), info)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(w.d.NodeID(), id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOpenCodeWorkerIdleAfterMissedEndEvent(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:missed-idle"})
	eventually(t, "worker is busy", func() bool { ls := w.d.sessionByID(res.SessionID); return ls != nil && w.d.infoOf(ls).Status == "busy" })
	if err := os.WriteFile(filepath.Join(repo, "fake-end-turn"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "worker is idle after missed event", func() bool { ls := w.d.sessionByID(res.SessionID); return ls != nil && w.d.infoOf(ls).Status == "idle" })
}

func TestOpenCodeWorkerQueueAfterMissedEndEvent(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:missed-idle"})
	eventually(t, "worker is busy", func() bool { ls := w.d.sessionByID(res.SessionID); return ls != nil && w.d.infoOf(ls).Status == "busy" })
	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "FAKE:queued-missed-idle"}), &sent)
	eventually(t, "turn queued", func() bool {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		for _, worker := range w.d.workers {
			if worker.sessionID == res.SessionID {
				return len(worker.turnQueue) == 1
			}
		}
		return false
	})
	if err := os.WriteFile(filepath.Join(repo, "fake-end-turn"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "queued turn delivered", func() bool { _, err := os.Stat(filepath.Join(repo, "fake-queued-delivered")); return err == nil })
	time.Sleep(300 * time.Millisecond)
	if got := w.d.infoOf(w.d.sessionByID(res.SessionID)).Status; got != "busy" {
		t.Fatalf("status while queued turn has not started: %s", got)
	}
	if err := os.WriteFile(filepath.Join(repo, "fake-run-queued"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "queued turn starts", func() bool {
		_, err := os.Stat(filepath.Join(repo, "fake-queued-started"))
		if err != nil {
			return false
		}
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		for _, worker := range w.d.workers {
			if worker.sessionID == res.SessionID {
				return !worker.turnAwaitingStart
			}
		}
		return false
	})
	if err := os.WriteFile(filepath.Join(repo, "fake-end-queued"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "queued turn finishes", func() bool { ls := w.d.sessionByID(res.SessionID); return ls != nil && w.d.infoOf(ls).Status == "idle" })
}

// A disk cleanup can remove an ended worker's worktree while its branch stays.
// The owner's next message makes the worktree again on that branch, with the
// commits it already holds, instead of failing because the branch exists.
func TestResumeRecreatesARemovedWorktreeOnItsBranch(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:edit FAKE:handback add work.txt", Isolation: protocol.IsolationWorktree})
	w.workerStopped(t, g, protocol.StopHandback)
	w.waitNotice(t, 1)
	before := gitOutT(t, repo, "rev-parse", res.Branch)
	if got := gitOutT(t, repo, "show", res.Branch+":work.txt"); got != "hello\nworld" {
		t.Fatalf("work.txt on the branch: %q", got)
	}

	// The cleanup removes the folder and leaves the branch.
	if err := os.RemoveAll(res.Worktree); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "worktree", "prune")
	if _, err := os.Stat(res.Worktree); err == nil {
		t.Fatal("the worktree folder is still there")
	}
	if gitOutT(t, repo, "rev-parse", "--verify", "refs/heads/"+res.Branch+"^{commit}") != before {
		t.Fatal("the branch did not survive the cleanup")
	}

	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"}), &sent)
	if r := w.replyTo(t, w.ownerID(), sent.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Errorf("follow-up: %+v", r)
	}
	if fi, err := os.Stat(res.Worktree); err != nil || !fi.IsDir() {
		t.Fatalf("the worktree was not made again: %v", err)
	}
	if got := gitOutT(t, res.Worktree, "rev-parse", "--abbrev-ref", "HEAD"); got != res.Branch {
		t.Errorf("the new worktree is on %q, want %q", got, res.Branch)
	}
	if got := gitOutT(t, res.Worktree, "show", "HEAD:work.txt"); got != "hello\nworld" {
		t.Errorf("the branch's commit is not in the new worktree: %q", got)
	}
	if got := gitOutT(t, res.Worktree, "rev-parse", res.Branch); got != before {
		t.Errorf("the branch moved from %s to %s", before, got)
	}
	if len(w.logs.lines("worker.resumed", "session="+res.SessionID)) != 1 {
		t.Errorf("no worker.resumed line: %v", w.logs.lines("worker.resumed"))
	}
}

// A quoted brief is an owner follow-up, including when the worker ended.
func TestWorkerOwnerQuotedBriefResumes(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) { c.Version = "0.4.130" })
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	w.waitNotice(t, 1)
	eventually(t, "the worker reports its end", func() bool {
		rows, _ := w.d.st.workers()
		return w.d.workerCount() == 0 && len(rows) == 1 && rows[0].Reported && rows[0].Resumable
	})
	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "[agent-net worker brief] quoted follow-up"}), &sent)
	if sent.Message.WorkerTask == nil || *sent.Message.WorkerTask {
		t.Fatalf("follow-up marked as task: %+v", sent.Message)
	}
	if r := w.replyTo(t, w.ownerID(), sent.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Fatalf("follow-up reply: %+v", r)
	}
}

func TestArchivedOldHandbackResumesByMessage(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:edit FAKE:handback first", Isolation: protocol.IsolationWorktree})
	w.waitNotice(t, 1)
	eventually(t, "handback ended", func() bool { r, ok, _ := w.d.st.workerBySession(res.SessionID); return ok && r.Reported && r.Resumable })
	if _, err := w.d.st.db.Exec(`UPDATE workers SET started_at=? WHERE session_id=?`, time.Now().Add(-24*time.Hour).UnixNano(), res.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.gw.Store().ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{res.SessionID}}); err != nil {
		t.Fatal(err)
	}
	w.d.cleanupWorkerSessions(t.Context())
	w.d.cleanupWorkers(t.Context())
	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"}), &sent)
	if sent.Message == nil {
		t.Fatalf("message not sent: %+v; daemon: %v; gateway: %v", sent, w.logs.lines(), g.logs.lines())
	}
	if reply := w.replyTo(t, w.ownerID(), sent.Message.ID); !strings.HasPrefix(reply.Body, "ok from worker") {
		t.Fatalf("reply: %+v", reply)
	}
}

func TestResumeRecreatesCleanEndedWorktree(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback clean task", Isolation: protocol.IsolationWorktree})
	w.workerStopped(t, g, protocol.StopHandback)
	w.waitNotice(t, 1)
	before := gitOutT(t, repo, "rev-parse", res.Branch)

	// The cleanup removes the folder and leaves the branch.
	if err := os.RemoveAll(res.Worktree); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "worktree", "prune")
	if _, err := os.Stat(res.Worktree); err == nil {
		t.Fatal("the worktree folder is still there")
	}
	if gitOutT(t, repo, "rev-parse", "--verify", "refs/heads/"+res.Branch+"^{commit}") != before {
		t.Fatal("the branch did not survive the cleanup")
	}

	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"}), &sent)
	if r := w.replyTo(t, w.ownerID(), sent.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Errorf("follow-up: %+v", r)
	}
	if fi, err := os.Stat(res.Worktree); err != nil || !fi.IsDir() {
		t.Fatalf("the worktree was not made again: %v", err)
	}
	if got := gitOutT(t, res.Worktree, "rev-parse", "--abbrev-ref", "HEAD"); got != res.Branch {
		t.Errorf("the new worktree is on %q, want %q", got, res.Branch)
	}

	if got := gitOutT(t, res.Worktree, "rev-parse", res.Branch); got != before {
		t.Errorf("the branch moved from %s to %s", before, got)
	}
	if len(w.logs.lines("worker.resumed", "session="+res.SessionID)) != 1 {
		t.Errorf("no worker.resumed line: %v", w.logs.lines("worker.resumed"))
	}
}

func TestWorkerResumeQueuedAtCapAndRestartsWhenSlotFrees(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Max = 1
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()

	// Start worker 1 and let it hand back and end.
	res1 := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	firstNotice := w.waitNotice(t, 1)[0]
	if !strings.Contains(firstNotice.Body, "status: done") {
		t.Fatalf("first worker notice: %s", firstNotice.Body)
	}
	eventually(t, "first worker ends after hand-back", func() bool {
		return w.d.workerCount() == 0
	})

	// Start worker 2 to occupy the only slot (cap is 1).
	res2 := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "occupy slot", Isolation: protocol.IsolationNone})
	if w.d.workerCount() != 1 {
		t.Fatalf("worker count = %d, want 1", w.d.workerCount())
	}

	// Message to ended worker 1 while at cap: must NOT error, must be queued.
	raw, err := w.cli.call("owner_send", protocol.OwnerSendRequest{To: res1.SessionID, Body: "fix round task"})
	if err != nil {
		t.Fatalf("send at cap failed: %v", err)
	}
	var sendResult struct {
		Message *protocol.Message `json:"message"`
		Routing string            `json:"routing"`
	}
	mustJSON(t, raw, &sendResult)
	if !strings.Contains(sendResult.Routing, "queued #1") {
		t.Fatalf("routing note %q, want queued #1", sendResult.Routing)
	}
	if w.d.workerCount() != 1 {
		t.Fatalf("worker count = %d, worker 1 should not have started yet", w.d.workerCount())
	}

	// Slot frees: stop worker 2.
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res2.SessionID})
	eventually(t, "worker 2 stopped", func() bool {
		return w.d.workerBySession(res2.SessionID) == nil
	})

	// Worker 1 restarts with the message when slot frees.
	eventually(t, "worker 1 resumed", func() bool {
		return len(w.logs.lines("worker.resumed", "session="+res1.SessionID)) == 1
	})

	// Worker 1 received the message and replies.
	r := w.replyTo(t, owner, sendResult.Message.ID)
	if !strings.HasPrefix(r.Body, "ok from worker") {
		t.Fatalf("worker 1 reply: %+v", r)
	}
}

func TestWorkerResumeQueuedCancelledByStop(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Max = 1
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	// Start worker 1 and let it hand back and end.
	res1 := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	w.waitNotice(t, 1)
	eventually(t, "first worker ends after hand-back", func() bool {
		return w.d.workerCount() == 0
	})

	// Start worker 2 to occupy the slot.
	res2 := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "occupy slot", Isolation: protocol.IsolationNone})

	// Message to ended worker 1 queues restart.
	raw := w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res1.SessionID, Body: "fix round task"})
	var sendResult struct {
		Routing string `json:"routing"`
	}
	mustJSON(t, raw, &sendResult)
	if !strings.Contains(sendResult.Routing, "queued #1") {
		t.Fatalf("routing note %q, want queued #1", sendResult.Routing)
	}

	// Stop worker 1 while its restart is queued: must remove from queue.
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res1.SessionID})

	// Free slot by stopping worker 2.
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res2.SessionID})
	eventually(t, "worker 2 stopped", func() bool {
		return w.d.workerBySession(res2.SessionID) == nil
	})

	// Worker 1 should NOT be resumed because its queued restart was cancelled.
	time.Sleep(200 * time.Millisecond)
	if len(w.logs.lines("worker.resumed", "session="+res1.SessionID)) > 0 {
		t.Errorf("worker 1 should not have resumed")
	}
}
