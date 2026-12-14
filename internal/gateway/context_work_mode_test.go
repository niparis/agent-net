package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A session reads the work mode its Agent resolves to. The Agent level sits
// above the repo level, so an Agent-level on_request replaces the global
// workers_code and the global line goes (decision 0098).
func TestContextTextAgentWorkModeReplacesTheGlobalLine(t *testing.T) {
	r := newPlaceRig(t)
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "global", Attr: "work_mode", Value: protocol.WorkModeWorkersCode})
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id='demo' WHERE id=?`, r.member); err != nil {
		t.Fatal(err)
	}
	got, err := r.s.contextText(r.member)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Work mode (global): prefer workers for code.") {
		t.Fatalf("global line missing before any Agent override:\n%s", got)
	}
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: "demo", Attr: "work_mode", Value: protocol.WorkModeOnRequest})
	if got, err = r.s.contextText(r.member); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "Work mode") {
		t.Fatalf("an Agent on_request still shows the global line:\n%s", got)
	}
	c, err := r.s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if c.WorkMode != protocol.WorkModeOnRequest || protocol.WorkModeLine(c) != "" {
		t.Fatalf("effective work mode %q, line %q", c.WorkMode, protocol.WorkModeLine(c))
	}
}

// A session that is not registered yet, with no Agent chosen, reads the charter
// of the Agent it will get: the repo's lead, or its member Agent when the lead
// already has a lead session.
func TestNewSessionCharterOfTheDefaultAgent(t *testing.T) {
	r := newPlaceRig(t)
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "global", Attr: "work_mode", Value: protocol.WorkModeWorkersCode})
	line := func() string {
		t.Helper()
		g, err := r.s.GraphFor("demo")
		if err != nil {
			t.Fatal(err)
		}
		if g, err = r.s.withNewSessionCharter(g, "demo", ""); err != nil {
			t.Fatal(err)
		}
		return protocol.NodeContext(g, "demo")
	}
	// The lead Agent of demo is "other", and no session leads it yet.
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='other'`); err != nil {
		t.Fatal(err)
	}
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: "other", Attr: "work_mode", Value: protocol.WorkModeOnRequest})
	if got := line(); protocol.WorkModeTextLine(got) != "" {
		t.Fatalf("the lead Agent's on_request is not read:\n%s", got)
	}
	// With a lead session, the new session is the member Agent "demo".
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id='other' WHERE id=?`, r.lead); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, r.lead); err != nil {
		t.Fatal(err)
	}
	c, err := r.s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.WorkModeLine(c)
	if want == "" {
		t.Fatalf("the member Agent resolves no work mode line, charter work mode %q", c.WorkMode)
	}
	if got := line(); !strings.Contains(got, want) {
		t.Fatalf("the member Agent has no work mode of its own, want %q:\n%s", want, got)
	}
}
