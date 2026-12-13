package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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

// newGeneratedGateway makes the data the slow paths see. live is the number of
// online sessions, history the offline rows kept from past sessions, changes
// the open delivery changes.
func newGeneratedGateway(b testing.TB, live, history, changes int) *generatedGateway {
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
	for i := 0; i < changes; i++ {
		caller := g.liveIDs[i%len(g.liveIDs)]
		change := fmt.Sprintf("ch_%012d", i)
		_, err := tx.Exec(`INSERT INTO delivery_changes (id,project,branch,target_branch,base_commit,head_commit,origin,caller,state,revision,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			change, fmt.Sprintf("proj%02d", i%20), fmt.Sprintf("feature/b%d", i), "main", fmt.Sprintf("%040x", i), fmt.Sprintf("%040x", i+1),
			"{}", caller, "open", 1, s.now().UnixNano(), s.now().UnixNano())
		if err != nil {
			b.Fatal(err)
		}
		_, err = tx.Exec(`INSERT INTO delivery_step_tasks (change_id,revision,step,owner_node,claimed_by,created_at)
			VALUES (?,?,?,?,?,?)`, change, 1, "review", g.nodes[0], g.liveIDs[(i+1)%len(g.liveIDs)], s.now().UnixNano())
		if err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return g
}

// BenchmarkGeneratedSessionStall is the gateway's minute stall check on a
// database with history, pending messages and open changes.
func BenchmarkGeneratedSessionStall(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, 300)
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
	g := newGeneratedGateway(b, 60, 4000, 300)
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
	g := newGeneratedGateway(b, 60, 4000, 300)
	gw := &Gateway{store: g.s, conns: map[string]*nodeConn{}}
	for _, node := range g.nodes {
		setTestConn(b, gw, node, &nodeConn{id: node})
	}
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
	g := newGeneratedGateway(b, 60, 4000, 300)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		si := g.live[i%len(g.live)]
		if _, _, err := g.s.UpsertSessionReport(g.idNode[si.SessionID], si); err != nil {
			b.Fatal(err)
		}
	}
}
