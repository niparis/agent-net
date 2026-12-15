package gateway

import (
	"encoding/json"
	"github.com/niparis/agent-net/internal/protocol"
	"strings"
	"testing"
	"time"
)

func TestEffectiveCharterLevels(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "repo", Node: "demo", Attr: "purpose", Value: "Repo purpose"},
		{Level: "agent", Node: "demo", Attr: "purpose", Value: "Agent purpose"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if c.Purpose != "Repo purpose\nAgent purpose" {
		t.Fatalf("effective %+v", c)
	}
	b, _ := json.Marshal(c)
	if strings.Contains(string(b), `"sources"`) {
		t.Fatalf("effective charter still carries provenance: %s", b)
	}
	repoOnly, err := s.EffectiveCharter("demo", "")
	if err != nil || repoOnly.Purpose != "Repo purpose" {
		t.Fatalf("repoOnly %+v %v", repoOnly, err)
	}
}

func TestCharterLevelWriteAndValidation(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	q := protocol.CharterSetRequest{Level: "repo", Node: "demo", Attr: "purpose", Value: "plain text"}
	if err := s.SetLevelCharter(q, "owner", true); err != nil {
		t.Fatal(err)
	}
	c, err := s.EffectiveCharter("demo", "")
	if err != nil || c.Purpose != "" {
		t.Fatalf("validation wrote %+v %v", c, err)
	}
	if err = s.SetLevelCharter(q, "owner", false); err != nil {
		t.Fatal(err)
	}
	c, err = s.EffectiveCharter("demo", "")
	if err != nil || c.Purpose != "plain text" {
		t.Fatalf("write %+v %v", c, err)
	}
}

func TestCharterExplicitLevelFields(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "repo", Node: "demo", Attr: "maturity", Value: "mature"},
		{Level: "repo", Node: "demo", Attr: "accepts", Value: "fixes"},
		{Level: "agent", Node: "demo", Attr: "refuses", Value: "secrets"},
		{Level: "agent", Node: "demo", Attr: "rules", Value: "short"},
		{Level: "global", Attr: "purpose", Value: "identity"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
}

func TestSessionReadCarriesEffectiveCharter(t *testing.T) {
	t.Parallel()
	a := protocol.AgentView{Charter: protocol.AgentCharter{Purpose: "plain text", Effective: &protocol.Charter{Purpose: "plain text"}}}
	row := sessionRow(a, true, time.Now(), func(s string) string { return s })
	if row.Charter == nil || row.Charter.Purpose != "plain text" {
		t.Fatalf("lost inherited charter: %+v", row.Charter)
	}
}

func setLevel(t *testing.T, s *Store, q protocol.CharterSetRequest) {
	t.Helper()
	if err := s.SetLevelCharter(q, "owner", false); err != nil {
		t.Fatal(err)
	}
}
