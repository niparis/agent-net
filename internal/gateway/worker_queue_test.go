package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func newGatewayQueueFixture(t *testing.T, replies ...func(protocol.WorkerLaunch) protocol.WorkerLaunched) *startsFixture {
	t.Helper()
	f := newTwoMachineChoice(t, replies...)
	t.Cleanup(f.g.stopBackground)
	return f
}

func queueRequest(f *startsFixture) protocol.WorkerStartFrame {
	return protocol.WorkerStartFrame{Owner: f.a, Level: "normal", WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Harness: "claude", Model: "claude-opus-5-5"}}
}

func queueStart(t *testing.T, f *startsFixture, p protocol.WorkerStartFrame) protocol.WorkerStartAnswer {
	t.Helper()
	a, err := f.g.workerStart(t.Context(), &nodeConn{id: f.nodeA}, p)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Queued || a.QueueID == "" || a.Hostname != "" || a.Position < 1 {
		t.Fatalf("want gateway queue without a host, got %+v", a)
	}
	t.Logf("frame: status=queued position=%d reason=%s", a.Position, a.Reason)
	return a
}

func queueReport(t *testing.T, f *startsFixture, node, room string) {
	t.Helper()
	raw, _ := json.Marshal(protocol.UsageReport{Workers: &protocol.WorkerLoad{Room: room, Headroom: 0.5}})
	if _, _, err := f.g.handleUsage(&nodeConn{id: node}, "node.usage", raw); err != nil {
		t.Fatal(err)
	}
}

// queuePlaced waits for a queued start to send its task to a worker on host,
// and checks that the owner got no notice for it.
func queuePlaced(t *testing.T, f *startsFixture, host string) {
	t.Helper()
	node := map[string]string{"h1": f.nodeA, "h2": f.nodeB}[host]
	eventually(t, "queued start placed", func() bool {
		var worker string
		_ = f.s.db.QueryRow(`SELECT recipient FROM messages WHERE sender=? AND type='request' ORDER BY rowid DESC LIMIT 1`, f.a).Scan(&worker)
		on, _ := f.s.SessionNode(worker)
		return on == node
	})
	f.g.bgWG.Wait()
	queueNoNotice(t, f)
}

// queueNoNotice fails when the queue sent the owner a notice, other than the
// one of a start that did not start.
func queueNoNotice(t *testing.T, f *startsFixture) {
	t.Helper()
	var body string
	err := f.s.db.QueryRow(`SELECT body FROM messages WHERE recipient=? AND idem_key LIKE '%gateway-queue:%' AND body NOT LIKE '%status: not started%'`, f.a).Scan(&body)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("queue notice %q: %v", body, err)
	}
}

func TestGatewayQueueUsesFirstMachineToFree(t *testing.T) {
	f := newGatewayQueueFixture(t)
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomCap})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomCap})
	queueStart(t, f, queueRequest(f))
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	queuePlaced(t, f, "h2")
}

func TestGatewayQueueWaitsForFreshReport(t *testing.T) {
	f := newGatewayQueueFixture(t)
	if _, err := f.s.db.Exec(`UPDATE projects SET path=? WHERE node_id=?`, "/other/shop", f.nodeB); err != nil {
		t.Fatal(err)
	}
	queueStart(t, f, queueRequest(f))
	queueReport(t, f, f.nodeA, protocol.RoomOK)
	queuePlaced(t, f, "h1")
}

func TestGatewayQueueContinueStaysOnItsMachine(t *testing.T) {
	f := newGatewayQueueFixture(t)
	old, err := f.s.UpsertSession(f.nodeB, protocol.SessionInfo{Harness: "claude", NativeID: "ended", Cwd: "/repo/shop", Model: "claude-opus-5-5", Worker: &protocol.WorkerInfo{Owner: f.a, Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	p := queueRequest(f)
	p.Continue = old
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomCap})
	a := queueStart(t, f, p)
	queueReport(t, f, f.nodeA, protocol.RoomOK)
	f.g.bgWG.Wait()
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE id=?`, a.QueueID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("continue left its machine: %d %v", n, err)
	}
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	queuePlaced(t, f, "h2")
}

func TestGatewayQueueStopRemovesStart(t *testing.T) {
	f := newGatewayQueueFixture(t)
	a := queueStart(t, f, queueRequest(f))
	out, err := f.g.workerStop(t.Context(), &nodeConn{id: f.nodeA}, protocol.WorkerStopFrame{Session: a.QueueID, Requester: f.a})
	if err != nil || out["stopped"] != true {
		t.Fatalf("stop: %v %v", out, err)
	}
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE id=?`, a.QueueID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("queued after stop: %d %v", n, err)
	}
	t.Log("frame: stopped=true queue removed")
}

func TestGatewayQueueAdmissionRaceKeepsFIFO(t *testing.T) {
	refuse := make(chan struct{})
	release := sync.OnceFunc(func() { close(refuse) })
	var calls atomic.Int32
	f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
		if calls.Add(1) == 1 {
			<-refuse
			return protocol.WorkerLaunched{NoRoom: true, Reason: "busy now"}
		}
		return protocol.WorkerLaunched{SessionID: "s_" + l.StartRef}
	})
	t.Cleanup(release)
	first := queueStart(t, f, queueRequest(f))
	second := queueStart(t, f, queueRequest(f))
	if second.Position != 2 {
		t.Fatalf("position=%d", second.Position)
	}
	f.g.bgWG.Wait() // the passes the two starts woke
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	eventuallyWithin(t, 10*time.Second, "admission refusal", func() bool { return calls.Load() == 1 })
	eventuallyWithin(t, 10*time.Second, "queue pass ended", func() bool { return !f.g.workerQueueRunning.Load() })
	// The drain can finish while the launch reply is still in flight. Wait
	// for the refused launch to restore its row before checking the order.
	release()
	f.g.bgWG.Wait()
	var head string
	if err := f.s.db.QueryRow(`SELECT id FROM gateway_worker_queue ORDER BY seq LIMIT 1`).Scan(&head); err != nil || head != first.QueueID {
		t.Fatalf("admission race changed FIFO: head=%s want=%s err=%v", head, first.QueueID, err)
	}
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	f.g.bgWG.Wait()
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender=? AND type='request'`, f.a).Scan(&n); err != nil || n != 2 {
		t.Fatalf("tasks sent=%d want=2 err=%v", n, err)
	}
	queueNoNotice(t, f)
}

func TestGatewayQueueChoosesOnlyCapableMachine(t *testing.T) {
	f := newGatewayQueueFixture(t)
	if _, err := f.s.SetNodeHarnesses(f.nodeA, []protocol.HarnessInfo{{Name: "opencode"}}); err != nil {
		t.Fatal(err)
	}
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
	a, err := f.g.workerStart(t.Context(), &nodeConn{id: f.nodeA}, queueRequest(f))
	if err != nil || a.NodeID != f.nodeB {
		t.Fatalf("only capable machine: %+v %v", a, err)
	}
}

func TestGatewayQueueWorkerEndWakesQueue(t *testing.T) {
	f := newGatewayQueueFixture(t)
	queueStart(t, f, queueRequest(f))
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
	ended, err := f.s.UpsertSession(f.nodeB, protocol.SessionInfo{Harness: "claude", NativeID: "ended", Worker: &protocol.WorkerInfo{Owner: f.a, Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.frame(t, f.nodeB, "worker.stopped", protocol.WorkerStopped{SessionID: ended, Harness: "claude", Reason: protocol.StopRequested}); err != nil {
		t.Fatal(err)
	}
	queuePlaced(t, f, "h2")
}

func TestGatewayQueuePinnedContinueDoesNotBlockFreeMachine(t *testing.T) {
	f := newGatewayQueueFixture(t)
	old, err := f.s.UpsertSession(f.nodeA, protocol.SessionInfo{Harness: "claude", NativeID: "pinned", Model: "claude-opus-5-5", Worker: &protocol.WorkerInfo{Owner: f.a, Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomCap})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
	p := queueRequest(f)
	p.Continue = old
	queueStart(t, f, p)
	if _, err := f.s.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at) VALUES(?,?,?,0,0)`, f.nodeB, "/repo/other", "other"); err != nil {
		t.Fatal(err)
	}
	p = queueRequest(f)
	p.Project = "other"
	a, err := f.g.workerStart(t.Context(), &nodeConn{id: f.nodeA}, p)
	if err != nil || a.Queued || a.NodeID != f.nodeB {
		t.Fatalf("free h2 blocked by continue on full h1: %+v %v", a, err)
	}
	t.Log("frame: h1 continue queued; new worker started on h2")
}

func TestGatewayQueueDrainSkipsBlockedProject(t *testing.T) {
	f := newGatewayQueueFixture(t)
	p := queueRequest(f)
	p.Machine = "h1"
	queueStart(t, f, p)
	p.Machine = "h2"
	queueStart(t, f, p)
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	queuePlaced(t, f, "h2")
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("blocked row lost: %d %v", n, err)
	}
}

func TestGatewayQueueKeepsStartAcrossMachineDisconnect(t *testing.T) {
	f := newGatewayQueueFixture(t)
	p := queueRequest(f)
	p.Machine = "h2"
	queueReport(t, f, f.nodeB, protocol.RoomCap)
	queueStart(t, f, p)
	f.g.bgWG.Wait()

	// The session snapshot still says online while the websocket is gone.
	f.g.mu.Lock()
	target := f.g.conns[f.nodeB]
	f.g.mu.Unlock()
	removeTestConn(f.g, f.nodeB)
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	f.g.bgWG.Wait()
	f.clock.advance(2 * time.Second)

	if got := queuedRows(t, f); got != 1 {
		t.Fatalf("start was lost during disconnect: rows=%d", got)
	}
	if notices := f.notices(t, f.a); len(notices) != 0 {
		t.Fatalf("transient disconnect sent a failure notice: %+v", notices)
	}

	setTestConn(t, f.g, f.nodeB, target)
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	queuePlaced(t, f, "h2")
	if got := queuedRows(t, f); got != 0 {
		t.Fatalf("started entry stayed queued: rows=%d", got)
	}
}

func TestGatewayQueueRetriesMachineOfflineError(t *testing.T) {
	if !retryQueuedStart(errMachineOffline) {
		t.Fatal("a queued start should wait when its selected machine disconnects during launch")
	}
	if retryQueuedStart(errors.New("machine h2 is offline")) {
		t.Fatal("retry should depend on the typed offline error, not its message")
	}
	if retryQueuedStart(errors.New("machine h2 does not accept workers")) {
		t.Fatal("a permanent launch refusal should not stay queued")
	}
}

func TestWorkerStartOfflinePickWrapsMachineOffline(t *testing.T) {
	f := newGatewayQueueFixture(t)
	f.g.mu.Lock()
	nc, ok := f.g.conns[f.nodeA]
	f.g.mu.Unlock()
	if !ok || nc == nil {
		t.Fatal("fixture node A is not connected")
	}
	removeTestConn(f.g, f.nodeA)

	p := queueRequest(f)
	p.Machine = f.s.hostname(f.nodeA)
	_, err := f.g.workerStart(t.Context(), &nodeConn{id: f.nodeA}, p, true)
	if !errors.Is(err, errMachineOffline) {
		t.Fatalf("workerStart error = %v, want errors.Is(err, errMachineOffline)", err)
	}
	setTestConn(t, f.g, f.nodeA, nc)
}

func queueExpirySetting(t *testing.T, f *startsFixture, key, value string) {
	t.Helper()
	if _, err := f.s.WriteSettings([]SettingsChange{{Key: key, Level: "repo", Scope: "shop", Value: settingValue(value)}}, "owner", "queue test"); err != nil {
		t.Fatal(err)
	}
}

func assertQueueDropped(t *testing.T, f *startsFixture, id, reason string) {
	t.Helper()
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE id=?`, id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("waiting start was not dropped: %d %v", n, err)
	}
	var body string
	if err := f.s.db.QueryRow(`SELECT body FROM messages WHERE recipient=? AND sender='agent-net' AND body LIKE '%status: not started%' ORDER BY rowid DESC LIMIT 1`, f.a).Scan(&body); err != nil || !strings.Contains(body, reason) {
		t.Fatalf("drop notice: %q %v", body, err)
	}
	t.Logf("frame: %s", body)
}

func TestGatewayQueueTimeoutIsFixed(t *testing.T) {
	f := newGatewayQueueFixture(t)
	p := queueRequest(f)
	p.Project = "/repo/shop"
	a := queueStart(t, f, p)
	f.clock.advance(2 * time.Hour)
	f.g.wakeWorkerQueue() // the expiry sweep
	f.g.bgWG.Wait()
	assertQueueDropped(t, f, a.QueueID, "it waited 2h0m0s in the queue")
	// The feed shows the drop with its project, for an owner with no session.
	if evs, err := f.s.Events("worker.not_started"); err != nil || len(evs) != 1 || !strings.Contains(evs[0], "project=shop") {
		t.Fatalf("events: %v %v", evs, err)
	}
}

func TestGatewayQueueOwnerGraceIsFixed(t *testing.T) {
	f := newGatewayQueueFixture(t)
	a := queueStart(t, f, queueRequest(f))
	if err := f.s.SetSessionOffline(f.nodeA, f.a); err != nil {
		t.Fatal(err)
	}
	f.g.wakeWorkerQueue()
	f.g.bgWG.Wait()
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE id=?`, a.QueueID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("owner grace was skipped: %d %v", n, err)
	}
	f.clock.advance(10 * time.Minute)
	f.g.wakeWorkerQueue()
	f.g.bgWG.Wait()
	assertQueueDropped(t, f, a.QueueID, "its owner ended or stayed offline while the start waited in the queue")
}

func TestGatewayQueueEmptyReportSkipsWake(t *testing.T) {
	f := newGatewayQueueFixture(t)
	began := time.Now()
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	f.g.bgWG.Wait()
	t.Logf("empty queue usage report elapsed: %s", time.Since(began))
	if n := f.g.workerQueueVersion.Load(); n != 0 {
		t.Fatalf("empty queue was woken %d times", n)
	}
}

func TestGatewayQueueCountSurvivesRestart(t *testing.T) {
	opts := Options{DataDir: seededDataDir(t)}
	g, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	p := protocol.WorkerStartFrame{Owner: "caller", WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test"}}
	a, err := g.enqueueWorker(t.Context(), &nodeConn{id: "node"}, p)
	if err != nil {
		t.Fatal(err)
	}
	if n := g.workerQueueCount.Load(); n != 1 {
		t.Fatalf("inserted count=%d", n)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	if n := reopened.workerQueueCount.Load(); n != 1 {
		t.Fatalf("restored count=%d", n)
	}
	if removed, err := reopened.deleteGatewayQueuedStart(a.QueueID); err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if removed, err := reopened.deleteGatewayQueuedStart(a.QueueID); err != nil || removed {
		t.Fatalf("duplicate remove: %v %v", removed, err)
	}
	if n := reopened.workerQueueCount.Load(); n != 0 {
		t.Fatalf("removed count=%d", n)
	}
	reopened.wakeWorkerQueue()
	if n := reopened.workerQueueVersion.Load(); n != 0 {
		t.Fatalf("empty restored queue woke %d times", n)
	}
}

func queuedRows(t *testing.T, f *startsFixture) (n int) {
	t.Helper()
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGatewayQueueDropsAnUnreadableRowAndGoesOn(t *testing.T) {
	f := newGatewayQueueFixture(t)
	bad := queueStart(t, f, queueRequest(f))
	queueStart(t, f, queueRequest(f))
	f.g.bgWG.Wait() // a drain woken by the enqueues may still hold the row it read
	if _, err := f.s.db.Exec(`UPDATE gateway_worker_queue SET request='{' WHERE id=?`, bad.QueueID); err != nil {
		t.Fatal(err)
	}
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	queuePlaced(t, f, "h2")
	eventually(t, "the unreadable row left", func() bool { return queuedRows(t, f) == 0 })
	f.g.bgWG.Wait() // the notice follows the row
	assertQueueDropped(t, f, bad.QueueID, "could not read the stored start")
}

// Machines with room start at once, and each takes one start until it answers.
func TestGatewayQueueStartsOnSeveralMachinesAtOnce(t *testing.T) {
	arrived, release := make(chan string, 3), make(chan struct{})
	f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
		arrived <- l.StartRef
		<-release
		return protocol.WorkerLaunched{SessionID: "s_" + l.StartRef}
	})
	t.Cleanup(func() { close(release) })
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomCap})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomCap})
	p := queueRequest(f)
	for _, host := range []string{"h1", "h2", "h1"} {
		p.Machine = host
		queueStart(t, f, p)
	}
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the second machine waited for the first to answer")
		}
	}
	// A new report does not forget the launch that has not answered.
	queueReport(t, f, f.nodeA, protocol.RoomOK)
	eventually(t, "queue pass ended", func() bool { return !f.g.workerQueueRunning.Load() })
	// The two on their way left the queue; the third waits for h1.
	if len(arrived) != 0 || queuedRows(t, f) != 1 {
		t.Fatalf("a machine got a second start before it answered: %d more, %d rows", len(arrived), queuedRows(t, f))
	}
}

func TestGatewayQueueHoldsARestartUntilItsMachineHasRoom(t *testing.T) {
	var full atomic.Bool
	var calls atomic.Int32
	full.Store(true)
	f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
		calls.Add(1)
		return protocol.WorkerLaunched{NoRoom: full.Load(), Reason: "busy"}
	})
	old, err := f.s.UpsertSession(f.nodeB, protocol.SessionInfo{Harness: "claude", NativeID: "ended", Model: "claude-opus-5-5", Worker: &protocol.WorkerInfo{Owner: f.a, Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetWorkerSessionEnded(f.nodeB, old); err != nil {
		t.Fatal(err)
	}
	send := func() string {
		t.Helper()
		note, _, err := f.g.resumeEndedWorker(t.Context(), &nodeConn{id: f.nodeA}, protocol.MsgSend{Sender: f.a, Recipient: old, Type: protocol.TypeRequest, Body: "again"})
		if err != nil {
			t.Fatal(err)
		}
		return note
	}
	if note := send(); !strings.Contains(note, "queued #1") || queuedRows(t, f) != 1 {
		t.Fatalf("note %q, rows %d", note, queuedRows(t, f))
	}
	// A second message does not ask the machine again.
	f.g.bgWG.Wait()
	before := calls.Load()
	if note := send(); !strings.Contains(note, "already waits") || calls.Load() != before || queuedRows(t, f) != 1 {
		t.Fatalf("note %q, calls %d then %d", note, before, calls.Load())
	}
	// A stop of the worker ends the wait.
	if _, err := f.g.workerStop(t.Context(), &nodeConn{id: f.nodeA}, protocol.WorkerStopFrame{Session: old, Requester: f.a}); err != nil {
		t.Fatal(err)
	}
	if n := queuedRows(t, f); n != 0 || f.g.workerQueueCount.Load() != 0 {
		t.Fatalf("a stopped worker's restart still waits: %d rows", n)
	}
}

func endedQueueWorker(t *testing.T, f *startsFixture) string {
	t.Helper()
	old, err := f.s.UpsertSession(f.nodeB, protocol.SessionInfo{Harness: "claude", NativeID: "ended", Model: "claude-opus-5-5", Worker: &protocol.WorkerInfo{Owner: f.a, Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetWorkerSessionEnded(f.nodeB, old); err != nil {
		t.Fatal(err)
	}
	return old
}

func TestMessageToQueuedWorkerHasNoEndedNotice(t *testing.T) {
	f := newGatewayQueueFixture(t, func(protocol.WorkerLaunch) protocol.WorkerLaunched {
		return protocol.WorkerLaunched{NoRoom: true, Reason: "busy"}
	})
	old := endedQueueWorker(t, f)
	if _, _, err := f.g.resumeEndedWorker(t.Context(), &nodeConn{id: f.nodeA}, protocol.MsgSend{Sender: f.a, Recipient: old, Type: protocol.TypeRequest, Body: "first"}); err != nil {
		t.Fatal(err)
	}
	f.g.bgWG.Wait()
	raw, _ := json.Marshal(protocol.MsgSend{Sender: f.a, Recipient: old, Type: protocol.TypeRequest, Body: "again", IdempotencyKey: "queued-message"})
	result, err := f.g.handle(t.Context(), &nodeConn{id: f.nodeA}, "msg.send", raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.(map[string]any)["routing"].(string), "already waits") {
		t.Fatalf("routing: %v", result)
	}
	t.Logf("frame: routing=%s", result.(map[string]any)["routing"])
	var count int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender='agent-net' AND recipient=? AND body LIKE '%it is an ended worker%'`, f.a).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ended notices: %d, %v", count, err)
	}
	t.Log("frame: contradictory ended-worker notices=0")
}

func TestGatewayQueueRestartsAWaitingWorker(t *testing.T) {
	var full atomic.Bool
	full.Store(true)
	var resumed atomic.Int32
	f := newGatewayQueueFixture(t, func(protocol.WorkerLaunch) protocol.WorkerLaunched {
		busy := full.Load()
		if !busy {
			resumed.Add(1)
		}
		return protocol.WorkerLaunched{NoRoom: busy}
	})
	old, err := f.s.UpsertSession(f.nodeB, protocol.SessionInfo{Harness: "claude", NativeID: "ended", Model: "claude-opus-5-5", Worker: &protocol.WorkerInfo{Owner: f.a, Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetWorkerSessionEnded(f.nodeB, old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.g.resumeEndedWorker(t.Context(), &nodeConn{id: f.nodeA}, protocol.MsgSend{Sender: f.a, Recipient: old, Type: protocol.TypeRequest, Body: "again"}); err != nil {
		t.Fatal(err)
	}
	f.g.bgWG.Wait()
	full.Store(false)
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	eventually(t, "the worker is resumed", func() bool { return resumed.Load() == 1 })
	f.g.bgWG.Wait()
	queueNoNotice(t, f)
	if n := queuedRows(t, f); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

func TestGatewayQueueIsListedWithUsage(t *testing.T) {
	f := newGatewayQueueFixture(t)
	a := queueStart(t, f, queueRequest(f))
	raw, _, err := f.g.handleUsage(&nodeConn{id: f.nodeA}, "query.usage", nil)
	if err != nil {
		t.Fatal(err)
	}
	q := raw.(protocol.UsageAnswer).Queue
	if len(q) != 1 || q[0].QueueID != a.QueueID || q[0].Position != 1 || q[0].Project != "shop" || q[0].Owner != f.a || q[0].QueuedAt == 0 || q[0].Reason == "" {
		t.Fatalf("queue: %+v", q)
	}
}

func TestGatewayQueueFollowsAReplacedOwner(t *testing.T) {
	f := newGatewayQueueFixture(t)
	a := queueStart(t, f, queueRequest(f))
	fresh, err := f.s.UpsertSession(f.nodeA, protocol.SessionInfo{Harness: "claude", NativeID: "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := f.s.ReplaceSession(f.nodeA, f.a, fresh); err != nil || !moved {
		t.Fatalf("replace: %v %v", moved, err)
	}
	var owner, asked string
	if err := f.s.db.QueryRow(`SELECT owner, json_extract(request,'$.owner_session') FROM gateway_worker_queue WHERE id=?`, a.QueueID).Scan(&owner, &asked); err != nil || owner != fresh || asked != fresh {
		t.Fatalf("owner %q, asked %q, want %q: %v", owner, asked, fresh, err)
	}
}

// An automatic start whose model the machine cannot run goes back into the
// queue with what it asked and runs where it can, unless its worker was
// stopped.
func TestGatewayQueueTakesBackAStartWhoseModelCannotRun(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		launches := make(chan protocol.WorkerLaunch, 4)
		f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
			launches <- l
			return protocol.WorkerLaunched{SessionID: "s_" + l.StartRef}
		})
		reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
		reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.4})
		p := queueRequest(f)
		p.Model, p.Harness = "auto", ""
		ans, err := f.g.workerStart(t.Context(), &nodeConn{id: f.nodeA}, p)
		if err != nil || ans.Queued {
			t.Fatalf("start: %+v %v", ans, err)
		}
		l := <-launches
		if err := f.s.startSession(f.nodeA, l.StartRef, ans.SessionID); err != nil {
			t.Fatal(err)
		}
		if stopped {
			if _, err := f.g.workerStop(t.Context(), &nodeConn{id: f.nodeA}, protocol.WorkerStopFrame{Session: ans.SessionID, Requester: f.a}); err != nil {
				t.Fatal(err)
			}
		}
		report := protocol.WorkerModelUnavailable{Ref: l.StartRef, Owner: f.a, Project: "shop", Harness: l.Harness, Model: l.Model, Failure: "Model unavailable"}
		bad := report
		bad.Owner = "s_other"
		if _, err := f.g.workerModelUnavailable(t.Context(), bad, f.nodeA); err == nil {
			t.Fatal("a report for another owner's start must be refused")
		}
		answer, err := f.g.workerModelUnavailable(t.Context(), report, f.nodeA)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := f.s.modelUnavailable(f.nodeA, l.Harness, l.Model); !ok {
			t.Fatal("the model is not marked unavailable on the machine")
		}
		f.g.bgWG.Wait()
		if stopped {
			if answer.Queued || queuedRows(t, f) != 0 || len(launches) != 0 {
				t.Fatalf("the stopped worker's task went on: %+v", answer)
			}
			continue
		}
		if !answer.Queued {
			t.Fatalf("answer: %+v", answer)
		}
		queuePlaced(t, f, "h2")
		if next := <-launches; next.Task != "test" {
			t.Fatalf("the next launch has task %q", next.Task)
		}
		f.g.bgWG.Wait()
	}
}

func TestGatewayQueueSlowLaunchDoesNotBlockWrites(t *testing.T) {
	launching, release := make(chan struct{}), make(chan struct{})
	f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
		close(launching)
		<-release
		return protocol.WorkerLaunched{SessionID: "s_" + l.StartRef}
	})
	t.Cleanup(sync.OnceFunc(func() { close(release) }))
	queueStart(t, f, queueRequest(f))
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	select {
	case <-launching:
	case <-time.After(2 * time.Second):
		t.Fatal("the queue did not launch the start")
	}
	raw, err := json.Marshal(protocol.SessionUpsert{Session: protocol.SessionInfo{Harness: "claude", NativeID: "during-launch"}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.g.handle(t.Context(), &nodeConn{id: f.nodeA}, "session.upsert", raw)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("session.upsert waited for the launch")
	}
}

func TestMessageToResumingWorkerHasNoEndedNotice(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := newGatewayQueueFixture(t, func(protocol.WorkerLaunch) protocol.WorkerLaunched {
		close(entered)
		<-release
		return protocol.WorkerLaunched{}
	})
	defer close(release)
	f.g.opts.ResumeAnswerWait = time.Millisecond
	old := endedQueueWorker(t, f)
	raw, _ := json.Marshal(protocol.MsgSend{Sender: f.a, Recipient: old, Type: protocol.TypeRequest, Body: "again", IdempotencyKey: "resume-message"})
	result, err := f.g.handle(t.Context(), &nodeConn{id: f.nodeA}, "msg.send", raw)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	if !strings.Contains(result.(map[string]any)["routing"].(string), "starting again") {
		t.Fatalf("routing: %v", result)
	}
	t.Logf("frame: routing=%s", result.(map[string]any)["routing"])
	var count int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender='agent-net' AND recipient=? AND body LIKE '%it is an ended worker%'`, f.a).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ended notices: %d, %v", count, err)
	}
	t.Log("frame: contradictory ended-worker notices=0")
}

func TestWorkerQueueSkipsRoomGateAndWakesOnRoomOK(t *testing.T) {
	launches := make(chan string, 2)
	f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
		launches <- l.StartRef
		return protocol.WorkerLaunched{SessionID: "s_" + l.StartRef}
	})
	cleaned := cleanUsage(protocol.UsageReport{
		Workers: &protocol.WorkerLoad{Room: protocol.RoomGate},
		TestSlot: &protocol.TestSlotUsage{
			Held:     true,
			Class:    protocol.SlotClassGate,
			Draining: true,
			Queued:   []protocol.TestSlotWaiter{{Class: protocol.SlotClassHeavy}},
		},
	})
	if cleaned.Workers.Room != protocol.RoomGate || cleaned.TestSlot.Class != protocol.SlotClassGate || !cleaned.TestSlot.Draining || cleaned.TestSlot.Queued[0].Class != protocol.SlotClassHeavy {
		t.Fatalf("cleanUsage stripped gate fields: %+v %+v", cleaned.Workers, cleaned.TestSlot)
	}
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomGate})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomCap})

	ans := queueStart(t, f, queueRequest(f))
	if !ans.Queued || queuedRows(t, f) != 1 || len(launches) != 0 {
		t.Fatalf("while nodeA is RoomGate: %+v rows=%d launches=%d", ans, queuedRows(t, f), len(launches))
	}
	// Transitioning nodeA from RoomGate to RoomOK wakes the queue and launches.
	queueReport(t, f, f.nodeA, protocol.RoomOK)
	select {
	case <-launches:
	case <-time.After(2 * time.Second):
		t.Fatal("queue did not launch after nodeA transitioned from RoomGate to RoomOK")
	}
	if queuedRows(t, f) != 0 {
		t.Fatalf("queued rows after RoomOK = %d, want 0", queuedRows(t, f))
	}
}

func TestGatewayQueueReasonNamesWhyEachMachineWasSkipped(t *testing.T) {
	f := newGatewayQueueFixture(t)
	launch := true
	harnesses := []protocol.HarnessInfo{{Name: "claude", Models: []string{"claude-opus-5-5"}}}
	nodeC, _, err := f.s.CreateNode("laptop", "darwin")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetNodeHello(f.nodeA, "gpu-box", "1"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetNodeHello(f.nodeB, "linux-box", "1"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetNodeHello(nodeC, "laptop", "1"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetNodeLaunch(nodeC, &launch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SetNodeHarnesses(nodeC, harnesses); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at) VALUES(?,?,?,0,0)`, nodeC, "/repo/shop", "shop"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.WriteSettings([]SettingsChange{
		{Key: "workers.max_per_machine", Level: "machine", Scope: f.nodeA, Value: json.RawMessage(`3`)},
		{Key: "workers.max_per_machine", Level: "machine", Scope: f.nodeB, Value: json.RawMessage(`6`)},
		{Key: "workers.max_per_machine", Level: "machine", Scope: nodeC, Value: json.RawMessage(`1`)},
		{Key: "machines.reserved", Level: "machine", Scope: nodeC, Value: json.RawMessage(`true`)},
		{Key: "machines.tags", Level: "machine", Scope: f.nodeA, Value: json.RawMessage(`["godot","gpu"]`)},
		{Key: "machines.tags", Level: "machine", Scope: f.nodeB, Value: json.RawMessage(`["godot","linux"]`)},
		{Key: "machines.tags", Level: "machine", Scope: nodeC, Value: json.RawMessage(`["earshot","mlx"]`)},
	}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Running: 0, Room: protocol.RoomGate})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Running: 2, Room: protocol.RoomCPU})
	reportRoom(t, f, nodeC, protocol.WorkerLoad{Running: 0, Room: protocol.RoomMem})

	ans := queueStart(t, f, queueRequest(f))
	want := "gpu-box: 0/3, gate slot; laptop: reserved; linux-box: 2/6, cpu full"
	if ans.Reason != "queued #1: "+want {
		t.Fatalf("enqueue reason = %q, want %q", ans.Reason, "queued #1: "+want)
	}
	queued, err := f.g.queuedStarts()
	if err != nil || len(queued) != 1 || queued[0].Reason != want {
		t.Fatalf("QueuedStarts = %+v err=%v, want reason %q", queued, err, want)
	}
	pending, err := f.g.workers().PendingStarts()
	if err != nil || len(pending) != 1 || pending[0].Reason != want {
		t.Fatalf("PendingStarts = %+v err=%v, want reason %q", pending, err, want)
	}
	if events, _ := f.s.Events("worker.queued"); len(events) != 1 || !strings.Contains(events[0], "gate slot") {
		t.Fatalf("worker.queued events = %v, want gate slot reason", events)
	}

	// Live updates show project removal immediately on the queued start.
	if _, err := f.s.db.Exec(`DELETE FROM projects WHERE node_id=?`, f.nodeA); err != nil {
		t.Fatal(err)
	}
	want = "gpu-box: no project; laptop: reserved; linux-box: 2/6, cpu full"
	pending, err = f.g.workers().PendingStarts()
	if err != nil || len(pending) != 1 || pending[0].Reason != want {
		t.Fatalf("PendingStarts after project removed = %+v err=%v, want reason %q", pending, err, want)
	}
}

func TestGatewayQueueReasonCoversMissingTagFullAndEarlierStart(t *testing.T) {
	f := newGatewayQueueFixture(t)
	if _, err := f.s.WriteSettings([]SettingsChange{
		{Key: "workers.max_per_machine", Level: "machine", Scope: f.nodeA, Value: json.RawMessage(`3`)},
		{Key: "workers.max_per_machine", Level: "machine", Scope: f.nodeB, Value: json.RawMessage(`6`)},
		{Key: "machines.tags", Level: "machine", Scope: f.nodeA, Value: json.RawMessage(`["gpu"]`)},
		{Key: "machines.tags", Level: "machine", Scope: f.nodeB, Value: json.RawMessage(`["linux"]`)},
	}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Running: 3, Room: protocol.RoomCap})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Running: 2, Room: protocol.RoomCPU})

	req := queueRequest(f)
	req.Requires = []string{"gpu"}
	a := queueStart(t, f, req)
	want1 := "h1: 3/3, full; h2: missing tag gpu"
	if a.Reason != "queued #1: "+want1 {
		t.Fatalf("first reason = %q, want %q", a.Reason, "queued #1: "+want1)
	}

	// A second start with the same harness sees "earlier start" when h1 later reports ok.
	req2 := queueRequest(f)
	req2.Requires = []string{"gpu"}
	b, err := f.g.enqueueWorker(t.Context(), &nodeConn{id: f.nodeA}, req2)
	if err != nil {
		t.Fatal(err)
	}
	f.g.bgWG.Wait()
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Running: 2, Room: protocol.RoomOK, Headroom: 0.5})
	pending, err := f.g.workers().PendingStarts()
	if err != nil || len(pending) != 2 {
		t.Fatalf("PendingStarts after h1 ok = %+v err=%v", pending, err)
	}
	want2 := "h1: 2/3, earlier start; h2: missing tag gpu"
	if pending[1].Reason != want2 || b.Position != 2 {
		t.Fatalf("second reason = %q (pos=%d), want %q (pos=2)", pending[1].Reason, b.Position, want2)
	}

	// Disconnecting the caller keeps the start queued; h1 shows offline while h2 shows the missing harness.
	req3 := queueRequest(f)
	req3.Harness = "pi"
	f.g.mu.Lock()
	delete(f.g.conns, f.nodeA)
	f.g.mu.Unlock()
	c, err := f.g.enqueueWorker(t.Context(), &nodeConn{id: f.nodeA}, req3)
	if err != nil {
		t.Fatal(err)
	}
	f.g.bgWG.Wait()
	want3 := "h1: offline; h2: no pi"
	if c.Reason != "queued #3: "+want3 {
		t.Fatalf("third enqueue reason = %q, want %q", c.Reason, "queued #3: "+want3)
	}
	pending, err = f.g.workers().PendingStarts()
	if err != nil || len(pending) != 3 || pending[2].Reason != want3 {
		t.Fatalf("PendingStarts third = %+v err=%v, want %q", pending, err, want3)
	}
}
