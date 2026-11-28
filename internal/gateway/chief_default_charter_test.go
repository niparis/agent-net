package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// chiefAgent is the Agent the chief session runs as in these tests.
const chiefAgent = "chief-of-staff"

// namedChiefRig is the place rig with its member session running as a chief
// Agent that has no charter yet.
func namedChiefRig(t *testing.T) placeRig {
	t.Helper()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'',1,1,0)`, chiefAgent, chiefAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, chiefAgent, r.member); err != nil {
		t.Fatal(err)
	}
	return r
}

// agentCharterValues reads the agent-level charter of agent.
func agentCharterValues(t *testing.T, s *Store, agent string) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT attr,value FROM charter_values WHERE level='agent' AND scope=?`, agent)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var attr, value string
		if err := rows.Scan(&attr, &value); err != nil {
			t.Fatal(err)
		}
		got[attr] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// rewindMigrations drops the schema version from v on and migrates again, as a
// gateway that never ran those steps would.
func rewindMigrations(t *testing.T, s *Store, v int) {
	t.Helper()
	if _, err := s.db.Exec(`DELETE FROM schema_version WHERE version>=?`, v); err != nil {
		t.Fatal(err)
	}
	if err := replayMigrations(t, s); err != nil {
		t.Fatal(err)
	}
}

// Naming a chief gives its Agent the default charter, so a new or reset chief
// needs no hand edits.
func TestChiefDefaultCharterFillsANewChief(t *testing.T) {
	r := namedChiefRig(t)
	if err := r.s.SetChief(protocol.ChiefSetRequest{SessionID: r.member}, "owner"); err != nil {
		t.Fatal(err)
	}
	got := agentCharterValues(t, r.s, chiefAgent)
	for _, attr := range []string{"accepts", "refuses", "escalate"} {
		if got[attr] == "" {
			t.Errorf("%s is empty after the chief was named: %v", attr, got)
		}
	}
	if got["work_mode"] != protocol.WorkModeOnRequest {
		t.Errorf("work_mode = %q, want %q: the chief must not run as workers_code", got["work_mode"], protocol.WorkModeOnRequest)
	}
}

// The default fills only empty fields. A value the owner set stays.
func TestChiefDefaultCharterKeepsTheOwnersWords(t *testing.T) {
	r := namedChiefRig(t)
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: chiefAgent, Attr: "refuses", Value: "Owner's own refuses"})
	if err := r.s.SetChief(protocol.ChiefSetRequest{SessionID: r.member}, "owner"); err != nil {
		t.Fatal(err)
	}
	got := agentCharterValues(t, r.s, chiefAgent)
	if got["refuses"] != "Owner's own refuses" {
		t.Errorf("refuses = %q, want the owner's words kept", got["refuses"])
	}
	if got["accepts"] == "" || got["escalate"] == "" {
		t.Errorf("the empty fields were not filled: %v", got)
	}
}

// A gateway that already has a chief gets the default once, on upgrade.
func TestChiefDefaultCharterFillsTheCurrentChiefOnUpgrade(t *testing.T) {
	r := namedChiefRig(t)
	if _, err := r.s.db.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES('chief_session',?,0)`, r.member); err != nil {
		t.Fatal(err)
	}
	rewindMigrations(t, r.s, migrationVersion(t, "chief of staff default charter (decision 0199)"))
	got := agentCharterValues(t, r.s, chiefAgent)
	for _, attr := range []string{"accepts", "refuses", "escalate"} {
		if got[attr] == "" {
			t.Errorf("%s is empty on upgrade: %v", attr, got)
		}
	}
	if got["work_mode"] != protocol.WorkModeOnRequest {
		t.Errorf("work_mode = %q on upgrade, want %q", got["work_mode"], protocol.WorkModeOnRequest)
	}
}

// The global rule that named agent_permission_propose goes, with its own text
// only: the other items of the same value stay. Decision 0198 removed the tool.
func TestStaleRuleNamingPermissionProposalsIsRemoved(t *testing.T) {
	r := newPlaceRig(t)
	const stale = "When you need a permission, propose it at once with agent_permission_propose; never ask first whether to propose it."
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "global", Attr: "rules", Value: "Keep the tests green; " + stale + "; Performance first."})
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: "demo", Attr: "rules", Value: stale})
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: "demo", Attr: "refuses", Value: "secrets"})

	rewindMigrations(t, r.s, migrationVersion(t, "remove the stale permission rule (decision 0199)"))

	var global string
	if err := r.s.db.QueryRow(`SELECT value FROM charter_values WHERE level='global' AND scope='' AND attr='rules'`).Scan(&global); err != nil {
		t.Fatal(err)
	}
	if want := "Keep the tests green; Performance first."; global != want {
		t.Fatalf("global rules = %q, want %q", global, want)
	}
	agent := agentCharterValues(t, r.s, "demo")
	if _, ok := agent["rules"]; ok {
		t.Fatalf("agent rules that were only the stale rule still stored: %q", agent["rules"])
	}
	if agent["refuses"] != "secrets" {
		t.Fatalf("agent refuses = %q, want the other field kept", agent["refuses"])
	}
	var left int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM charter_values WHERE instr(value,'agent_permission_propose')>0`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d charter value(s) still name agent_permission_propose", left)
	}
}
