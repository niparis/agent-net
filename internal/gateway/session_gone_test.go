package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A session whose process is gone is asked back only while its lead is online,
// and a worker never is. The wake claim is taken before session.remove answers,
// so it shows whether a wake was asked for.
func TestGoneSessionIsWokenOnlyWithItsLeadOnline(t *testing.T) {
	for name, tc := range map[string]struct {
		worker, leadAway, woken bool
	}{
		"lead online":         {woken: true},
		"lead machine asleep": {leadAway: true},
		"worker":              {worker: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStore(t)
			g := &Gateway{store: s, logger: log.New(io.Discard, "", 0)}
			node := func(host string) string {
				id, _, err := s.CreateNode(host, "linux")
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			here, there := node("ha"), node("hb")
			session := func(node, native string, worker *protocol.WorkerInfo) string {
				id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Mode: protocol.ModeBackground,
					Repo: protocol.RepoInfo{Root: "/code/demo", Project: "demo"}, Worker: worker})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			lead := session(there, "lead", nil)
			var worker *protocol.WorkerInfo
			if tc.worker {
				worker = &protocol.WorkerInfo{ID: "w_1", Owner: lead}
			}
			member := session(here, "member", worker)
			resetTestConns(g)
			fakeOwnerNode(t, g, here, func(protocol.Header, []byte) error { return nil })
			if tc.leadAway {
				if err := s.SetNodeOffline(there); err != nil {
					t.Fatal(err)
				}
			}

			raw, _ := json.Marshal(protocol.SessionRemove{SessionID: member, Gone: true})
			if _, err := g.handle(context.Background(), &nodeConn{id: here}, "session.remove", raw); err != nil {
				t.Fatal(err)
			}
			var claimed int64
			if err := s.db.QueryRow(`SELECT wake_attempted_at FROM sessions WHERE id=?`, member).Scan(&claimed); err != nil {
				t.Fatal(err)
			}
			if (claimed != 0) != tc.woken {
				t.Fatalf("wake asked = %v, want %v", claimed != 0, tc.woken)
			}
		})
	}
}
