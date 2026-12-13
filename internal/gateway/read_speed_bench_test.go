package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// benchSessions makes a store with online and offline sessions in projects.
func benchSessions(b *testing.B, online, offline, projects int) (*Store, *clock, string, string) {
	b.Helper()
	s, c := newTestStore(b)
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		b.Fatal(err)
	}
	var first string
	for i := range online + offline {
		p := fmt.Sprintf("p%d", i%projects)
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: fmt.Sprintf("n%d", i), Cwd: "/code/" + p,
			Repo: protocol.RepoInfo{Root: "/code/" + p, Project: p}})
		if err != nil {
			b.Fatal(err)
		}
		if i >= online {
			if err := s.SetSessionOffline(node, id); err != nil {
				b.Fatal(err)
			}
		} else if first == "" {
			first = id
		}
	}
	return s, c, node, first
}

func BenchmarkReadSpeedAgentsOnlineCold(b *testing.B) {
	s, _, _, _ := benchSessions(b, 20, 500, 10)
	for b.Loop() {
		s.rc = readCache{}
		if _, err := s.Agents(protocol.QueryAgents{OnlineOnly: true}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadSpeedSettingsCold(b *testing.B) {
	s, _, _, _ := benchSessions(b, 1, 0, 1)
	for b.Loop() {
		s.rc = readCache{}
		if _, err := s.SettingsSnapshot(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadSpeedStepDeliverable(b *testing.B) {
	s, c, _, _ := benchSessions(b, 1, 0, 1)
	for b.Loop() {
		c.advance(time.Second)
		if _, err := s.stepTaskDeliverable(nodeTaskTarget{id: "none"}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadSpeedQuietStallCheck(b *testing.B) {
	s, _, _, _ := benchSessions(b, 20, 500, 10)
	for b.Loop() {
		if err := s.checkSessionStalls(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadSpeedProjects(b *testing.B) {
	s, _, _, _ := benchSessions(b, 60, 0, 30)
	for b.Loop() {
		if _, err := s.Projects(""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadSpeedOwnerUse(b *testing.B) {
	g, err := New(Options{DataDir: seededDataDir(b), Retention: DefaultRetention()})
	if err != nil {
		b.Fatal(err)
	}
	defer g.Close()
	node, _, err := g.store.CreateNode("box", "linux")
	if err != nil {
		b.Fatal(err)
	}
	id, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "typed"})
	if err != nil {
		b.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"session_id": id, "prompt": true, "text": "hello"})
	for b.Loop() {
		if _, err := g.handle(context.Background(), &nodeConn{id: node}, "session.owner_use", raw); err != nil {
			b.Fatal(err)
		}
	}
}
