package gateway

import (
	"fmt"
	"testing"
)

// benchPlaceStore builds a 40-node typed graph: 40 agents, 40 repos,
// repo leads, held back text and live sessions for half the nodes.
func benchPlaceStore(b *testing.B) *Store {
	b.Helper()
	s, _ := newTestStore(b)
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`); err != nil {
		b.Fatal(err)
	}
	if err := s.loadGraphRefs(); err != nil {
		b.Fatal(err)
	}
	now := s.now().UnixNano()
	for i := 0; i < 40; i++ {
		agent, repo := fmt.Sprintf("agent-%02d", i), fmt.Sprintf("repo-%02d", i)
		if _, err := s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES(?,?,?,?,?)`, agent, agent, "architect", now, now); err != nil {
			b.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(?,?,?,?,?)`, repo, repo, now, now, agent); err != nil {
			b.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id=? WHERE id=?`, agent, repo); err != nil {
			b.Fatal(err)
		}
		if i%2 == 0 {
			if _, err := s.db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,name,last_seen,online,agent_id,repo_id,archived_at,worker) VALUES(?,?,?,?,?,?,?,?,?,0,'')`,
				"session-"+repo, "node", "claude", "native-"+repo, agent, now, 1, agent, repo); err != nil {
				b.Fatal(err)
			}
		}
	}
	return s
}

// BenchmarkGraphViewPlaces40 measures the owner Graph read with place data on
// a 40 node graph.
func BenchmarkGraphViewPlaces40(b *testing.B) {
	s := benchPlaceStore(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.GraphForRefWithPlaces(nil, true); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkGraphViewNoPlaces40 is the same read without place data.
func BenchmarkGraphViewNoPlaces40(b *testing.B) {
	s := benchPlaceStore(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.GraphForRefWithPlaces(nil, false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPlaceIndex40 measures the one-pass place load on its own.
func BenchmarkPlaceIndex40(b *testing.B) {
	s := benchPlaceStore(b)
	repos, agents, err := s.RepoAgents()
	if err != nil {
		b.Fatal(err)
	}
	now := s.now()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.buildPlaceIndex(repos, agents, now); err != nil {
			b.Fatal(err)
		}
	}
}
