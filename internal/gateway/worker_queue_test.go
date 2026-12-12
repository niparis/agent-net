package gateway

import (
	"encoding/json"
	"strings"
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

func queuePlaced(t *testing.T, f *startsFixture, host string) {
	t.Helper()
	var body string
	eventually(t, "queued start placed", func() bool {
		_ = f.s.db.QueryRow(`SELECT body FROM messages WHERE recipient=? AND idem_key LIKE 'gateway-queue:%' ORDER BY rowid DESC LIMIT 1`, f.a).Scan(&body)
		return strings.Contains(body, "status: started") && strings.Contains(body, host)
	})
	t.Logf("frame: %s", body)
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
	var calls atomic.Int32
	f := newGatewayQueueFixture(t, func(l protocol.WorkerLaunch) protocol.WorkerLaunched {
		if !l.NoQueue {
			return protocol.WorkerLaunched{Reason: "missing no_queue"}
		}
		if calls.Add(1) == 1 {
			return protocol.WorkerLaunched{NoRoom: true, Reason: "busy now"}
		}
		return protocol.WorkerLaunched{SessionID: "s_" + l.StartRef}
	})
	first := queueStart(t, f, queueRequest(f))
	second := queueStart(t, f, queueRequest(f))
	if second.Position != 2 {
		t.Fatalf("position=%d", second.Position)
	}
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	eventually(t, "admission refusal", func() bool { return calls.Load() == 1 })
	eventually(t, "queue pass ended", func() bool { return !f.g.workerQueueRunning.Load() })
	var head string
	if err := f.s.db.QueryRow(`SELECT id FROM gateway_worker_queue ORDER BY seq LIMIT 1`).Scan(&head); err != nil || head != first.QueueID {
		t.Fatalf("admission race changed FIFO: head=%s want=%s err=%v", head, first.QueueID, err)
	}
	queueReport(t, f, f.nodeB, protocol.RoomOK)
	eventually(t, "both tasks sent", func() bool {
		var n int
		_ = f.s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE idem_key LIKE 'gateway-queue:%' AND body LIKE '%status: started%'`).Scan(&n)
		return n == 2
	})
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

func TestGatewayQueueTimeoutUsesExistingSetting(t *testing.T) {
	f := newGatewayQueueFixture(t)
	queueExpirySetting(t, f, "workers.queue_timeout", `"1m"`)
	p := queueRequest(f)
	p.Project = "/repo/shop"
	a := queueStart(t, f, p)
	f.clock.advance(time.Minute)
	queueReport(t, f, f.nodeB, protocol.RoomCap)
	f.g.bgWG.Wait()
	assertQueueDropped(t, f, a.QueueID, "it waited 1m0s in the queue")
}

func TestGatewayQueueOwnerGraceUsesExistingSetting(t *testing.T) {
	f := newGatewayQueueFixture(t)
	queueExpirySetting(t, f, "workers.caller_gone_grace", `"1m"`)
	a := queueStart(t, f, queueRequest(f))
	if err := f.s.SetSessionOffline(f.nodeA, f.a); err != nil {
		t.Fatal(err)
	}
	queueReport(t, f, f.nodeB, protocol.RoomCap)
	f.g.bgWG.Wait()
	var n int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE id=?`, a.QueueID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("owner grace was skipped: %d %v", n, err)
	}
	f.clock.advance(time.Minute)
	queueReport(t, f, f.nodeB, protocol.RoomCap)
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
