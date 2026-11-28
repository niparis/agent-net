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
	if !strings.Contains(got, "Work mode: workers write all code (global).") {
		t.Fatalf("global line missing before any Agent override:\n%s", got)
	}
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: "demo", Attr: "work_mode", Value: protocol.WorkModeOnRequest})
	if got, err = r.s.contextText(r.member); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "Work mode:") {
		t.Fatalf("an Agent on_request still shows the global line:\n%s", got)
	}
}
