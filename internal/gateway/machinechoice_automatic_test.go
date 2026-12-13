package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/protocol"
)

// newTwoMachineChoice is the startsFixture with project "shop" on both
// machines, both accepting workers with the same harnesses, and a worker
// profile the picker can choose on either. The owner session a lives on nodeA.
func newTwoMachineChoice(t *testing.T, launchReply ...func(protocol.WorkerLaunch) protocol.WorkerLaunched) *startsFixture {
	t.Helper()
	f := newStartsFixture(t)
	f.g.opts.TestNoBriefChecks = true
	launch := true
	harnesses := []protocol.HarnessInfo{
		{Name: "claude", Models: []string{"claude-opus-5-5"}},
		{Name: "opencode", Models: []string{"deepseek/deepseek-v4.1-flash"}},
	}
	for _, node := range []string{f.nodeA, f.nodeB} {
		if err := f.s.SetNodeHello(node, f.s.hostname(node), "1"); err != nil {
			t.Fatal(err)
		}
		if err := f.s.SetNodeLaunch(node, &launch); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.SetNodeHarnesses(node, harnesses); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at) VALUES(?,?,?,0,0)`, node, "/repo/shop", "shop"); err != nil {
			t.Fatal(err)
		}
		client, received := connectTestNode(t, f.g, node, true)
		serveLaunches(t, f.g, node, client, received, launchReply...)
	}
	// These tests are about the reports: each one says what it has heard.
	f.g.usage.mu.Lock()
	clear(f.g.usage.m)
	f.g.usage.mu.Unlock()
	if err := f.s.saveWorkerProfiles([]protocol.WorkerProfile{
		{Name: "opus", Harness: "claude", Model: "claude-opus-5-5", Effort: "high"},
		{Name: "deepseek", Harness: "opencode", Model: "deepseek/deepseek-v4.1-flash", Effort: "high"},
	}); err != nil {
		t.Fatal(err)
	}
	scoresJSON := `[{"match":"claude-opus-5-5","score":60},{"match":"deepseek/deepseek-v4.1-flash","score":50}]`
	if _, err := f.s.db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES (?,'network','network','',?,0) ON CONFLICT (key,level,scope,item) DO UPDATE SET value=excluded.value`, scoresKey, scoresJSON); err != nil {
		t.Fatal(err)
	}
	return f
}

// serveLaunches answers the gateway's worker.launch for a node with a running
// worker, so a start completes without a harness process.
func serveLaunches(t *testing.T, g *Gateway, node string, client *websocket.Conn, received <-chan []byte, launchReply ...func(protocol.WorkerLaunch) protocol.WorkerLaunched) {
	t.Helper()
	ctx := t.Context()
	go func() {
		for n := 1; ; n++ {
			select {
			case <-ctx.Done():
				return
			case raw := <-received:
				var h protocol.Header
				if json.Unmarshal(raw, &h) != nil || h.ID == "" {
					continue
				}
				var answer any
				var replyErr error
				var launch protocol.WorkerLaunch
				switch h.Type {
				case "worker.launch":
					_ = json.Unmarshal(raw, &launch)
					answer = protocol.WorkerLaunched{SessionID: fmt.Sprintf("s_room_%d", n)}
					if len(launchReply) > 0 {
						_ = json.Unmarshal(raw, &launch)
						answer = launchReply[0](launch)
					}
				case "worker.continue":
					var c protocol.WorkerContinue
					_ = json.Unmarshal(raw, &c)
					launch = protocol.WorkerLaunch{StartRef: c.StartRef, Owner: c.Requester, Harness: "claude", Model: "claude-opus-5-5", Project: "shop"}
					answer = protocol.WorkerContinued{WorkerLaunched: protocol.WorkerLaunched{SessionID: fmt.Sprintf("s_room_%d", n), Task: "continued task"}, Project: "shop", Harness: "claude", Model: "claude-opus-5-5"}
				case "worker.resume":
					var r protocol.WorkerResume
					_ = json.Unmarshal(raw, &r)
					res := protocol.WorkerResumeResult{}
					if len(launchReply) > 0 {
						got := launchReply[0](protocol.WorkerLaunch{StartRef: r.Session, Owner: r.Requester})
						res.NoRoom, res.Reason = got.NoRoom, got.Reason
					}
					answer = res
				case "worker.kill", "worker.validate_stop":
					answer = struct{}{}
				case "worker.task":
					var p protocol.WorkerQueuedStart
					_ = json.Unmarshal(raw, &p)
					_, _, replyErr = g.store.StoreMessage(protocol.MsgSend{Sender: p.Owner, Recipient: p.SessionID, Body: p.Task, Type: protocol.TypeRequest, WorkerTask: true, WorkerTaskRef: p.Ref})
					answer = struct{}{}
				default:
					continue
				}
				var launched *protocol.WorkerLaunched
				switch v := answer.(type) {
				case protocol.WorkerLaunched:
					launched = &v
				case protocol.WorkerContinued:
					launched = &v.WorkerLaunched
				}
				if launched != nil && launched.SessionID != "" {
					id, e := g.store.UpsertSession(node, protocol.SessionInfo{Harness: launch.Harness, NativeID: launch.StartRef, Model: launch.Model, Worker: &protocol.WorkerInfo{Owner: launch.Owner, Project: launch.Project}})
					replyErr = e
					launched.SessionID = id
					if c, ok := answer.(protocol.WorkerContinued); ok {
						c.WorkerLaunched = *launched
						answer = c
					} else {
						answer = *launched
					}
				}
				res, err := protocol.EncodeResult(h.ID, answer, replyErr)
				if err == nil {
					_ = client.Write(ctx, websocket.MessageText, res)
				}
			}
		}
	}()
}

// reportRoom records a fresh load report for a machine.
func reportRoom(t *testing.T, f *startsFixture, node string, load protocol.WorkerLoad) {
	t.Helper()
	f.g.usage.set(node, f.clock.now(), protocol.UsageReport{Workers: &load})
}

func TestCallerProjectStartUsesMachineWithRoom(t *testing.T) {
	f := newTwoMachineChoice(t)
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomCap, Headroom: 0})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.6})
	raw, _ := json.Marshal(protocol.UsageReport{Workers: &protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.6}})
	began := time.Now()
	if _, _, err := f.g.handleUsage(&nodeConn{id: f.nodeB}, "node.usage", raw); err != nil {
		t.Fatal(err)
	}
	f.g.bgWG.Wait()
	t.Logf("usage report elapsed: %s", time.Since(began))
	began = time.Now()
	ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal", CallerProject: true, CallerPath: "/repo/shop",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
	if err != nil {
		t.Fatal(err)
	}
	if ans.NodeID != f.nodeB {
		t.Fatalf("start landed on %s, want the machine with room", ans.Hostname)
	}
	t.Logf("placement elapsed: %s", time.Since(began))
	t.Logf("frame: status=started machine=%s project=%s", ans.Hostname, ans.Project)
}

// The caller's exact folder decides the folder on the caller's machine, but
// never the machine: the room rule picks the machine (decision 0018, amended).
func TestCallerProjectFolderFollowsTheChosenMachine(t *testing.T) {
	f := newTwoMachineChoice(t)
	const own = "/repo/shop-own"
	seeFolder(t, f, f.nodeA, own)
	start := func() protocol.WorkerStartAnswer {
		t.Helper()
		ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal", CallerProject: true, CallerPath: own,
			WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
		if err != nil {
			t.Fatal(err)
		}
		return ans
	}

	// The caller's machine has room: its exact folder wins over /repo/shop.
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.6})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomCap, Headroom: 0})
	ans := start()
	if ans.NodeID != f.nodeA || ans.Path != own {
		t.Fatalf("start landed on %s at %s, want the caller's folder %s on its machine", ans.Hostname, ans.Path, own)
	}
	t.Logf("frame: status=started machine=%s path=%s", ans.Hostname, ans.Path)

	// The caller's machine is full: the worker goes to the other machine.
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomCap, Headroom: 0})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.6})
	ans = start()
	if ans.NodeID != f.nodeB || ans.Path != "/repo/shop" {
		t.Fatalf("start landed on %s at %s, want the other machine at /repo/shop", ans.Hostname, ans.Path)
	}
	t.Logf("frame: status=started machine=%s path=%s", ans.Hostname, ans.Path)
}

// An automatic start names no harness. It goes to the machine with the fewest
// workers, even when the other one has more free memory and CPU (decision 0018).
func TestAutomaticStartPicksTheMachineWithFewestWorkers(t *testing.T) {
	f := newTwoMachineChoice(t)
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Running: 6, Room: protocol.RoomOK, Headroom: 0.62})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Running: 1, Room: protocol.RoomOK, Headroom: 0.40})

	ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
	if err != nil {
		t.Fatalf("workerStart: %v", err)
	}
	if ans.NodeID != f.nodeB {
		t.Fatalf("automatic start landed on %s, want the machine with fewer workers (note %q)", ans.Hostname, ans.MachineNote)
	}
	if !strings.Contains(ans.MachineNote, "picked h2: fewest workers") || !strings.Contains(ans.MachineNote, "h1 6 running") {
		t.Fatalf("machine_note %q does not say why the machine won", ans.MachineNote)
	}
}

// A burst of starts with no new load report between them spreads across two
// equal machines. Each start counts against the machine it went to.
func TestBurstOfAutomaticStartsSpreadsAcrossEqualMachines(t *testing.T) {
	f := newTwoMachineChoice(t)
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.5})

	perMachine := map[string]int{}
	for i := range 4 {
		ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal",
			WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
		if err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
		perMachine[ans.NodeID]++
	}
	if perMachine[f.nodeA] != 2 || perMachine[f.nodeB] != 2 {
		t.Fatalf("a burst of 4 starts landed %v, want 2 on each machine", perMachine)
	}
}

// A start that names a harness keeps the most-room rule (decision 0018).
func TestNamedHarnessStartPicksTheRoomiestMachine(t *testing.T) {
	f := newTwoMachineChoice(t)
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Running: 4, Room: protocol.RoomOK, Headroom: 0.08})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Running: 0, Room: protocol.RoomOK, Headroom: 0.62})

	ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Harness: "claude", Model: "auto"}})
	if err != nil {
		t.Fatalf("workerStart: %v", err)
	}
	if ans.NodeID != f.nodeB {
		t.Fatalf("named harness start landed on %s, want the machine with more room (note %q)", ans.Hostname, ans.MachineNote)
	}
	if !strings.Contains(ans.MachineNote, "picked h2: fewest workers") {
		t.Fatalf("machine_note %q does not say why the machine won", ans.MachineNote)
	}
}

// A machine without a fresh load report is left out. The machine that has room
// still takes the start, so a stale or missing report never pins the start to
// the caller's own machine.
func TestStartSkipsMachineWithoutAFreshLoadReport(t *testing.T) {
	f := newTwoMachineChoice(t)
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.6})
	stale := f.clock.now().Add(-time.Duration(protocol.UsageStaleSeconds+1) * time.Second)
	f.g.usage.set(f.nodeA, stale, protocol.UsageReport{Workers: &protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.05}})

	ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal", CallerProject: true, CallerPath: "/repo/shop",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
	if err != nil {
		t.Fatalf("workerStart with one stale report: %v", err)
	}
	if ans.NodeID != f.nodeB {
		t.Fatalf("start landed on %s, want the machine with a fresh report (note %q)", ans.Hostname, ans.MachineNote)
	}
	t.Logf("frame: status=started machine=%s project=%s note=%q", ans.Hostname, ans.Project, ans.MachineNote)
}

// unregisterShop removes the registration of project shop on one machine, so
// that machine only has the folders its sessions used.
func unregisterShop(t *testing.T, f *startsFixture, node string) {
	t.Helper()
	if _, err := f.s.db.Exec(`DELETE FROM projects WHERE node_id=? AND name=?`, node, "shop"); err != nil {
		t.Fatal(err)
	}
}

// seeFolder records a session in a folder named shop on one machine. With no
// registration for that folder, it is a seen-only project.
func seeFolder(t *testing.T, f *startsFixture, node, path string) {
	t.Helper()
	if _, err := f.s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "seen-" + path, Cwd: path,
		Repo: protocol.RepoInfo{Root: path, Project: "shop"}}); err != nil {
		t.Fatal(err)
	}
}

// A project that one machine registers is never started from a folder that
// only sessions used on another machine, even when that machine has more room.
func TestNamedProjectNeverStartsFromASeenOnlyFolder(t *testing.T) {
	f := newTwoMachineChoice(t)
	unregisterShop(t, f, f.nodeB)
	seeFolder(t, f, f.nodeB, "/seen/shop")
	reportRoom(t, f, f.nodeA, protocol.WorkerLoad{Running: 4, Room: protocol.RoomOK, Headroom: 0.08})
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Running: 0, Room: protocol.RoomOK, Headroom: 0.62})

	ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
	if err != nil {
		t.Fatalf("workerStart: %v", err)
	}
	if ans.NodeID != f.nodeA {
		t.Fatalf("start landed on %s, want the machine that registers shop (note %q)", ans.Hostname, ans.MachineNote)
	}
}

// A project that no machine registers still starts from the folder its
// sessions used.
func TestSeenOnlyProjectStillStartsFromItsSeenFolder(t *testing.T) {
	f := newTwoMachineChoice(t)
	unregisterShop(t, f, f.nodeA)
	unregisterShop(t, f, f.nodeB)
	seeFolder(t, f, f.nodeB, "/seen/shop")
	reportRoom(t, f, f.nodeB, protocol.WorkerLoad{Room: protocol.RoomOK, Headroom: 0.6})

	ans, err := f.g.workerStart(context.Background(), &nodeConn{id: f.nodeA}, protocol.WorkerStartFrame{Owner: f.a, Level: "normal",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "shop", Task: "test", Model: "auto"}})
	if err != nil {
		t.Fatalf("workerStart: %v", err)
	}
	if ans.NodeID != f.nodeB {
		t.Fatalf("start landed on %s, want the machine with the seen folder (note %q)", ans.Hostname, ans.MachineNote)
	}
}
