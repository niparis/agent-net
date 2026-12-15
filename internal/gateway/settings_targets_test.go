package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func targetNamesakes(t *testing.T) (*Store, string) {
	t.Helper()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("fixture", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at) VALUES('shop','shop',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('agent-shop','shop','',0,0,0)`); err != nil {
		t.Fatal(err)
	}
	return s, node
}

func TestSettingsTargetRepoAndAgentNamesakes(t *testing.T) {
	t.Parallel()
	s, _ := targetNamesakes(t)
	repo, err := s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "repo", Name: "shop"})
	if err != nil || repo.Target == nil {
		t.Fatalf("repo: %+v %v", repo, err)
	}
	agent, err := s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "agent", Name: "shop"})
	if err != nil || agent.Target == nil {
		t.Fatalf("agent: %+v %v", agent, err)
	}
	if repo.Target.Kind != "repo" || repo.Target.ID != "shop" || agent.Target.Kind != "agent" || agent.Target.ID != "agent-shop" {
		t.Fatalf("namesakes conflated: %+v / %+v", repo.Target, agent.Target)
	}
	if network, err := s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "network"}); err != nil || network.Target == nil || network.Target.Kind != "network" {
		t.Fatalf("network: %+v %v", network, err)
	}
}

func TestSettingsTargetAmbiguousAndUnknown(t *testing.T) {
	t.Parallel()
	s, _ := targetNamesakes(t)
	if _, err := s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('shop-two','shop','',0,0,0)`); err != nil {
		t.Fatal(err)
	}
	resolution, err := s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "agent", Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Target != nil || len(resolution.Choices) != 2 {
		t.Fatalf("ambiguous resolution: %+v", resolution)
	}
	for _, c := range resolution.Choices {
		if c.Ref.Kind != "agent" || c.Name != "shop" || c.Ref.ID == "" {
			t.Fatalf("choice: %+v", c)
		}
	}
	if _, err = s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "repo", Name: "missing"}); err == nil || !strings.Contains(err.Error(), "unknown repo") {
		t.Fatalf("unknown repo: %v", err)
	}
	if _, err = s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "agent", Name: ""}); err == nil {
		t.Fatal("agent without a name accepted")
	}
	if _, err = s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "network", Name: "shop"}); err == nil {
		t.Fatal("network with a name accepted")
	}
}
