package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/delivery"
	"github.com/niparis/agent-net/internal/protocol"
)

// generatedGateway is a gateway database the size a long-running gateway
// reaches: many historical session rows, a few dozen live sessions, pending
// messages and open changes. It is made here, never read from the real file.
type generatedGateway struct {
	s       *Store
	nodes   []string
	live    []protocol.SessionInfo
	liveIDs []string
	idNode  map[string]string
}

// BenchmarkSessionUpsertWhileNodeIsSlow measures a relevant report while a
// previous dispatch is waiting on a node. Run with -benchtime=1x.
func BenchmarkSessionUpsertWhileNodeIsSlow(b *testing.B) {
	g := newGeneratedGateway(b, 2, 0, 0, 0)
	gw := newGeneratedGatewayLink(b, g)
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	gw.deliveryOnce.Do(func() {
		gw.deliveryCoord.Store(delivery.NewCoordinator(g.s.delivery(), delivery.CoordDeps{
			BeginNudgeBatch: func(ctx context.Context, _ protocol.Message) (context.Context, func()) {
				return ctx, func() {
					select {
					case <-entered:
					default:
						close(entered)
						<-release
					}
				}
			},
		}))
	})
	go func() { defer close(finished); gw.dispatchStepTasks(context.Background()) }()
	<-entered
	si := g.live[0]
	si.Status = "busy"
	raw, err := json.Marshal(protocol.SessionUpsert{Session: si})
	if err != nil {
		b.Fatal(err)
	}
	timer := time.AfterFunc(250*time.Millisecond, func() { releaseOnce.Do(func() { close(release) }) })
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := gw.handle(context.Background(), &nodeConn{id: g.idNode[si.SessionID]}, "session.upsert", raw); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	timer.Stop()
	releaseOnce.Do(func() { close(release) })
	<-finished
}

// The live gateway keeps a few thousand finished changes and tens of open or
// merged ones.
const (
	liveOpenChanges = 40
	liveDoneChanges = 3000
)

// newGeneratedGateway makes the data the slow paths see. live is the number of
// online sessions, history the offline rows kept from past sessions, changes
// the open delivery changes, done the finished changes with their revisions
// and evidence.
func newGeneratedGateway(b testing.TB, live, history, changes, done int) *generatedGateway {
	b.Helper()
	s, err := OpenStore(filepath.Join(b.TempDir(), "gw.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	s.tempFolders = []string{}
	g := &generatedGateway{s: s, idNode: map[string]string{}}
	for i := 0; i < 40; i++ {
		id, _, err := s.CreateNode(fmt.Sprintf("host%02d", i), "linux")
		if err != nil {
			b.Fatal(err)
		}
		if err := s.SetNodeHello(id, fmt.Sprintf("host%02d", i), "0.5.291"); err != nil {
			b.Fatal(err)
		}
		g.nodes = append(g.nodes, id)
	}
	const batch = 500
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < history; i++ {
		node := g.nodes[i%len(g.nodes)]
		_, err := tx.Exec(`INSERT INTO sessions (id,node_id,harness,native_id,cwd,status,online,last_seen,last_active,repo_root,repo_project)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			fmt.Sprintf("s_hist%012d", i), node, "claude", fmt.Sprintf("old-%d", i), "/work/old",
			[]string{"idle", "exited", "done"}[i%3], 0, int64(i), int64(i), "/work/old", fmt.Sprintf("proj%02d", i%20))
		if err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < live; i++ {
		node := g.nodes[i%len(g.nodes)]
		project := fmt.Sprintf("proj%02d", i%20)
		root := "/work/" + project
		si := protocol.SessionInfo{Harness: "claude", NativeID: fmt.Sprintf("native-%d", i), Cwd: root, PID: 1000 + i, Name: "task",
			Status: []string{"idle", "busy"}[i%2], Repo: protocol.RepoInfo{Root: root, Worktree: root, Project: project, Branch: "main"},
			HarnessActivity: s.now().Unix()}
		id, err := s.UpsertSession(node, si)
		if err != nil {
			b.Fatal(err)
		}
		si.SessionID = id
		g.live = append(g.live, si)
		g.liveIDs = append(g.liveIDs, id)
		g.idNode[id] = node
	}
	tx, err = s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	// A long-running gateway keeps many finished messages, and messages that
	// wait for sessions which are offline.
	for i := 0; i < 30000; i++ {
		state, sender := "acked", g.nodes[0]
		if i%6 == 0 {
			state = "stored"
		} else if i%2 == 0 {
			sender = "agent-net" // finished notices
		}
		_, err := tx.Exec(`INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			fmt.Sprintf("m_old_%d", i), fmt.Sprintf("c_old_%d", i), sender, fmt.Sprintf("s_hist%012d", i%(history+1)), "peer", "x", 1,
			fmt.Sprintf("k_old_%d", i), i, s.now().Add(24*time.Hour).UnixNano(), state)
		if err != nil {
			b.Fatal(err)
		}
	}
	// Pending messages give the idle sessions a reason to be checked for a
	// stuck delivery, as most live sessions have in the real file.
	for i := 0; i < live; i++ {
		for j := 0; j < 3; j++ {
			_, err := tx.Exec(`INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("m_%d_%d", i, j), fmt.Sprintf("c_%d", i), g.nodes[0], g.liveIDs[i], "peer", "x", 1,
				fmt.Sprintf("k_%d_%d", i, j), s.now().UnixNano()-int64(j)*1000, s.now().Add(24*time.Hour).UnixNano(), "stored")
			if err != nil {
				b.Fatal(err)
			}
		}
	}
	// Peers ask each other a few hundred things a day.
	for i := 0; i < 600; i++ {
		_, err := tx.Exec(`INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			fmt.Sprintf("m_req_%d", i), fmt.Sprintf("c_req_%d", i), g.liveIDs[i%len(g.liveIDs)], g.liveIDs[(i+1)%len(g.liveIDs)], "request", "x", 1,
			fmt.Sprintf("k_req_%d", i), s.now().Add(-time.Duration(i)*time.Minute).UnixNano(), s.now().Add(24*time.Hour).UnixNano(),
			[]string{"acked", "delivered"}[i%2])
		if err != nil {
			b.Fatal(err)
		}
	}
	// Some repos have a merger, which is offline in one of them.
	for i, session := range []string{g.liveIDs[0], g.liveIDs[1], "s_hist000000000000"} {
		project := fmt.Sprintf("proj%02d", i)
		if _, err := tx.Exec(`INSERT INTO repos (id,display_name,created_at,updated_at,merger_node,merger_session) VALUES (?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET merger_session=excluded.merger_session`,
			project, project, s.now().Unix(), s.now().Unix(), g.nodes[i], session); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < changes; i++ {
		// Every other caller is gone, so its steps wait for its next session.
		caller := g.liveIDs[i%len(g.liveIDs)]
		if i%2 == 0 {
			caller = fmt.Sprintf("s_hist%012d", i)
		}
		change := fmt.Sprintf("ch_%012d", i)
		head := fmt.Sprintf("%040x", i+1)
		project := fmt.Sprintf("proj%02d", i%20)
		// One change in five has merged and waits for its check.
		state, step, after, merged := "open", "review", 0, ""
		if i%5 == 4 {
			state, step, after, merged = "merged", "verify", 1, head
		}
		// Ages spread over two days, so some steps are past the stuck limit.
		at := s.now().Add(-time.Duration(i) * time.Hour).Unix()
		_, err := tx.Exec(`INSERT INTO delivery_changes (id,project,branch,target_branch,base_commit,head_commit,merged_commit,origin,caller,state,revision,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			change, project, fmt.Sprintf("feature/b%d", i), "main", fmt.Sprintf("%040x", i), head, merged,
			"{}", caller, state, 1, at, at)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO delivery_revisions (change_id,number,branch,commit_hash,at,diff_stat)
			VALUES (?,?,?,?,?,?)`, change, 1, fmt.Sprintf("feature/b%d", i), head, at, "1 file changed"); err != nil {
			b.Fatal(err)
		}
		// Each owner kind, with part of the tasks claimed by an agent.
		owner := []string{callerTaskOwner, mergerTaskOwner, project, g.nodes[0]}[i%4]
		claimed := ""
		if i%8 >= 6 {
			claimed = g.liveIDs[(i+1)%len(g.liveIDs)]
		}
		_, err = tx.Exec(`INSERT INTO delivery_step_tasks (change_id,revision,step,after_merge,owner_node,claimed_by,created_at)
			VALUES (?,?,?,?,?,?,?)`, change, 1, step, after, owner, claimed, at)
		if err != nil {
			b.Fatal(err)
		}
	}
	// Finished changes keep every revision and the evidence that passed each
	// step, as the live file does. Nothing reads them per pass today, so they
	// are the scale a slow scan has to stay clear of.
	for i := 0; i < done; i++ {
		caller := g.liveIDs[i%len(g.liveIDs)]
		change := fmt.Sprintf("ch_done%08d", i)
		head := fmt.Sprintf("%040x", i)
		merged := fmt.Sprintf("%040x", i+7)
		if _, err := tx.Exec(`INSERT INTO delivery_changes (id,project,branch,target_branch,base_commit,head_commit,merged_commit,origin,caller,state,revision,created_at,updated_at,done)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			change, fmt.Sprintf("proj%02d", i%20), fmt.Sprintf("done/b%d", i), "main", head, head, merged,
			"{}", caller, "done", 2, s.now().Unix(), s.now().Unix(), `["checked"]`); err != nil {
			b.Fatal(err)
		}
		for rev := 1; rev <= 2; rev++ {
			commit := head
			if rev == 2 {
				commit = merged
			}
			if _, err := tx.Exec(`INSERT INTO delivery_revisions (change_id,number,branch,commit_hash,at,diff_stat)
				VALUES (?,?,?,?,?,?)`, change, rev, fmt.Sprintf("done/b%d", i), commit, s.now().Unix(), "2 files changed"); err != nil {
				b.Fatal(err)
			}
			for j, step := range []string{"review", "test", "merge", "release"} {
				afterMerge := 0
				if j > 2 {
					afterMerge = 1
				}
				if _, err := tx.Exec(`INSERT INTO delivery_evidence (change_id,revision,step,after_merge,result,commit_hash,fields,by_session,at)
					VALUES (?,?,?,?,?,?,?,?,?)`, change, rev, step, afterMerge, "pass", commit, "{}",
					g.liveIDs[(i+j)%len(g.liveIDs)], s.now().Unix()); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return g
}

// newGeneratedGatewayLink makes a gateway whose nodes are connected, so a pass
// that hands out a step reaches the same delivery code it does live.
func newGeneratedGatewayLink(b testing.TB, g *generatedGateway) *Gateway {
	gw := &Gateway{store: g.s, conns: map[string]*nodeConn{}}
	b.Cleanup(func() {
		if c := gw.deliveryCoord.Load(); c != nil {
			c.Close()
		}
	})
	for _, node := range g.nodes {
		setTestConn(b, gw, node, &nodeConn{id: node})
	}
	return gw
}

// BenchmarkGeneratedDispatchStepTasks is one dispatch pass on the live shape:
// tens of open changes with ready tasks and a few thousand done changes with
// their revisions and evidence. The first pass hands out the waiting tasks;
// the measured passes are the steady state the expiry loop and every relevant
// session report keep paying for.
func BenchmarkGeneratedDispatchStepTasks(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, liveOpenChanges, liveDoneChanges)
	gw := newGeneratedGatewayLink(b, g)
	gw.dispatchStepTasks(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gw.dispatchStepTasks(context.Background())
	}
}

// BenchmarkGeneratedSessionStall is the gateway's minute stall check on a
// database with history, pending messages and open changes.
func BenchmarkGeneratedSessionStall(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, liveOpenChanges, liveDoneChanges)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := g.s.checkSessionStalls(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkGeneratedSessionUpsert is a full session report that changes, so
// the skip path does not apply, as when a status or activity time moves.
func BenchmarkGeneratedSessionUpsert(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, liveOpenChanges, liveDoneChanges)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		si := g.live[i%len(g.live)]
		si.LastActive = g.s.now().Unix() + int64(i) + 1
		if _, _, err := g.s.UpsertSessionReport(g.idNode[si.SessionID], si); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkGeneratedSessionUpsertHandle is the whole session.upsert request:
// the handler, the delivery sweeps a changed report starts and the pending
// message lookup that follows every report.
func BenchmarkGeneratedSessionUpsertHandle(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, liveOpenChanges, liveDoneChanges)
	gw := newGeneratedGatewayLink(b, g)
	// The first pass hands out every waiting step once. It is not the cost of
	// a report.
	gw.dispatchStepTasks(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		si := g.live[i%len(g.live)]
		// The status differs from the last report of this session each time.
		si.Status = []string{"idle", "busy"}[(i+i/len(g.live)+1)%2]
		si.LastActive = g.s.now().Unix() + int64(i) + 1
		raw, err := json.Marshal(protocol.SessionUpsert{Session: si})
		if err != nil {
			b.Fatal(err)
		}
		node := g.idNode[si.SessionID]
		if _, err := gw.handle(context.Background(), gw.conns[node], "session.upsert", raw); err != nil {
			b.Fatal(err)
		}
		// answer() runs this after the handler. The test link cannot carry a
		// delivery, so only the lookup runs here.
		if _, err := g.s.Pending(node, false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkGeneratedSessionKeepalive is a report that repeats the last one,
// which the daemon sends every two minutes for every live session.
func BenchmarkGeneratedSessionKeepalive(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, liveOpenChanges, liveDoneChanges)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		si := g.live[i%len(g.live)]
		if _, _, err := g.s.UpsertSessionReport(g.idNode[si.SessionID], si); err != nil {
			b.Fatal(err)
		}
	}
}
