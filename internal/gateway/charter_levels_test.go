package gateway

import (
	"encoding/json"
	"github.com/niparis/agent-net/internal/protocol"
	"strings"
	"testing"
	"time"
)

func TestEffectiveCharterLevelsAndSources(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "repo", Node: "demo", Attr: "purpose", Value: "Repo purpose"},
		{Level: "repo", Node: "demo", Attr: "refuses", Value: "production"},
		{Level: "agent", Node: "demo", Attr: "refuses", Value: "secrets"},
		{Level: "agent", Node: "demo", Attr: "accepts", Value: "fixes"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if c.Purpose != "Repo purpose" || c.Escalate != "" || c.Rules != "" || c.Accepts != "fixes" || c.Refuses != "production; secrets" {
		t.Fatalf("effective %+v", c)
	}
	b, _ := json.Marshal(c)
	if !strings.Contains(string(b), `"sources"`) || c.Sources == nil || len((*c.Sources)["refuses"]) != 2 || (*c.Sources)["accepts"][0].Level != "agent" {
		t.Fatalf("sources %s", b)
	}
	empty, err := s.EffectiveCharter("demo", "")
	if err != nil || empty.Escalate != "" {
		t.Fatalf("empty %+v %v", empty, err)
	}
}

func TestCharterLevelUndoAndValidation(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	q := protocol.CharterSetRequest{Level: "repo", Node: "demo", Attr: "rules", Value: "plain text"}
	if err := s.SetLevelCharter(q, "owner", true); err != nil {
		t.Fatal(err)
	}
	c, err := s.EffectiveCharter("demo", "")
	if err != nil || c.Rules != "" {
		t.Fatalf("validation wrote %+v %v", c, err)
	}
	if err = s.SetLevelCharter(q, "owner", false); err != nil {
		t.Fatal(err)
	}
	if err = s.GraphUndo(0, "owner"); err != nil {
		t.Fatal(err)
	}
	c, err = s.EffectiveCharter("demo", "")
	if err != nil || c.Rules != "" {
		t.Fatalf("undo %+v %v", c, err)
	}
}

func TestCharterExplicitLevelFields(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "agent", Node: "demo", Attr: "maturity", Value: "mature"},
		{Level: "agent", Node: "demo", Attr: "purpose", Value: "identity"},
		{Level: "repo", Node: "demo", Attr: "accepts", Value: "fixes"},
		{Level: "global", Attr: "maturity", Value: "mature"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
}

func TestSessionReadCharterSources(t *testing.T) {
	t.Parallel()
	sources := protocol.CharterSources{"rules": {{Level: "repo", Value: "plain text"}}}
	a := protocol.AgentView{Charter: protocol.AgentCharter{Effective: &protocol.Charter{Rules: "plain text", Sources: &sources}}}
	row := sessionRow(a, true, time.Now(), func(s string) string { return s })
	if row.Charter == nil || row.Charter.Rules != "plain text" || row.Charter.Sources == nil {
		t.Fatalf("lost inherited charter: %+v", row.Charter)
	}
}

func setLevel(t *testing.T, s *Store, q protocol.CharterSetRequest) {
	t.Helper()
	if err := s.SetLevelCharter(q, "owner", false); err != nil {
		t.Fatal(err)
	}
}
