package gateway

import (
	"database/sql"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The one placement rule of decision 0205, case by case: the CTO, the chief,
// two Repo leads, members by their own Repo, an Agent in two Repos, a Repo
// with no lead session, a session in no Repo and a worker.
func TestSessionParentRule(t *testing.T) {
	t.Parallel()
	g := placeGraph{
		lead:     map[string]string{"proj-lead": "s_proj", "web-lead": "s_web", "helper": "s_h1"},
		leads:    map[string]bool{"proj-lead": true, "web-lead": true, "idle-lead": true},
		repoLead: map[string]string{"proj": "proj-lead", "web": "web-lead", "idle": "idle-lead"},
		cto:      "s_cto",
		chief:    "s_chief",
		callers: map[string]placeSession{
			"s_m1":    {id: "s_m1", agent: "helper", repo: "proj"},
			"s_proj":  {id: "s_proj", agent: "proj-lead", repo: "proj"},
			"s_cto":   {id: "s_cto", agent: "cto", root: true},
			"s_i":     {id: "s_i", agent: "x", repo: "idle"},
			"s_y":     {id: "s_y"},
			"s_wcall": {id: "s_wcall", agent: "helper", repo: "proj", worker: "s_m1"},
		},
	}
	for _, c := range []struct {
		name   string
		s      placeSession
		parent string
	}{
		{"worker under the session that started it", placeSession{id: "s_w", agent: "helper", repo: "proj", worker: "s_caller"}, "s_caller"},
		{"a member's worker under the member's lead", placeSession{id: "s_w", agent: "helper", repo: "proj", worker: "s_m1"}, "s_proj"},
		{"a lead's worker under the lead", placeSession{id: "s_w", agent: "helper", repo: "proj", worker: "s_proj"}, "s_proj"},
		{"the CTO's worker under the CTO", placeSession{id: "s_w", agent: "helper", repo: "proj", worker: "s_cto"}, "s_cto"},
		{"a worker of a Repo with no lead stays under its caller", placeSession{id: "s_w", repo: "idle", worker: "s_i"}, "s_i"},
		{"a worker of a session in no Repo stays under its caller", placeSession{id: "s_w", worker: "s_y"}, "s_y"},
		{"a worker's worker stays under its caller", placeSession{id: "s_w2", worker: "s_wcall"}, "s_wcall"},
		{"owner, CTO and bots are roots", placeSession{id: "s_cto", agent: "cto", root: true}, ""},
		{"the chief session is a root", placeSession{id: "s_chief", agent: "helper", repo: "proj"}, ""},
		{"a Repo's lead session under the CTO", placeSession{id: "s_proj", agent: "proj-lead", repo: "proj"}, "s_cto"},
		{"a lead session working in another Repo stays under the CTO", placeSession{id: "s_web", agent: "web-lead", repo: "proj"}, "s_cto"},
		{"another session of the lead Agent under its lead session", placeSession{id: "s_proj2", agent: "proj-lead", repo: "proj"}, "s_proj"},
		{"a member under its own Repo's lead", placeSession{id: "s_m1", agent: "helper", repo: "proj"}, "s_proj"},
		{"the same Agent in another Repo under that Repo's lead", placeSession{id: "s_m2", agent: "helper", repo: "web"}, "s_web"},
		{"a merger under its Repo's lead", placeSession{id: "s_merge", agent: "proj-merger", repo: "proj"}, "s_proj"},
		{"a Repo whose lead has no session: under the CTO", placeSession{id: "s_i", agent: "x", repo: "idle"}, "s_cto"},
		{"a session in no Repo: under the CTO", placeSession{id: "s_y"}, "s_cto"},
	} {
		parent, noParent := sessionParent(c.s, g)
		if parent != c.parent || noParent != "" {
			t.Errorf("%s: got (%q, %q), want %q", c.name, parent, noParent, c.parent)
		}
	}
}

// The session list carries the computed parent, and only a live lead session
// counts: a replaced one no longer places its Repo's members.
func TestAgentListCarriesTheSessionParent(t *testing.T) {
	t.Parallel()
	s, ids := orgReadRig(t)
	parents := func() map[string][2]string {
		agents, err := s.Agents(protocol.QueryAgents{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][2]string{}
		for _, a := range agents {
			out[a.SessionID] = [2]string{a.Parent, a.NoParent}
		}
		return out
	}
	got := parents()
	for session, want := range map[string][2]string{
		ids["lead"]:     {"", ""},
		ids["lead-2"]:   {ids["lead"], ""},
		ids["member"]:   {ids["lead"], ""},
		ids["member-2"]: {ids["lead"], ""},
	} {
		if got[session] != want {
			t.Fatalf("session %s placed %v, want %v (all: %v)", session, got[session], want, got)
		}
	}
	if _, err := s.db.Exec(`UPDATE sessions SET replaced_by='s_gone' WHERE id=?`, ids["lead"]); err != nil {
		t.Fatal(err)
	}
	if got := parents()[ids["member-2"]]; got[0] == ids["lead"] {
		t.Fatalf("member-2 with a replaced lead session placed %v, want the no lead marker", got)
	}
}

// Rule 5: a leading Agent with no lead pin and no live session draws its most
// recently active session as its lead, without writing anything; once a
// session is live and pinned, the pin places the tree.
func TestAllOfflineLeadingAgentDrawsAsOneRow(t *testing.T) {
	t.Parallel()
	s, ids := orgReadRig(t)
	node := ""
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, ids["lead"]).Scan(&node); err != nil {
		t.Fatal(err)
	}
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "lead-3", Repo: protocol.RepoInfo{Root: "/w/lead", Project: "lead"}})
	if err != nil {
		t.Fatal(err)
	}
	ids["lead-3"] = id
	// lead-2 was active last, by last_active for one and last_seen for another.
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE sessions SET agent_id='lead', online=0, last_active=CASE id WHEN ? THEN 300 ELSE 100 END,
			last_seen=CASE id WHEN ? THEN 200 ELSE 100 END WHERE id IN (?,?,?)`,
			[]any{ids["lead-2"], ids["lead-3"], ids["lead"], ids["lead-2"], ids["lead-3"]}},
		{`UPDATE agents SET lead_session=NULL WHERE id='lead'`, nil},
	} {
		if _, err := s.db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	placed := func() map[string][2]string {
		agents, err := s.Agents(protocol.QueryAgents{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][2]string{}
		for _, a := range agents {
			out[a.SessionID] = [2]string{a.Parent, a.NoParent}
		}
		return out
	}
	want := func(got map[string][2]string, lead string) {
		t.Helper()
		if got[lead][1] != "" {
			t.Fatalf("drawn lead %s has marker %q (all: %v)", lead, got[lead][1], got)
		}
		for _, session := range []string{"lead", "lead-2", "lead-3", "member"} {
			if ids[session] == lead {
				continue
			}
			if got[ids[session]] != [2]string{lead, ""} {
				t.Fatalf("session %s placed %v, want under %s (all: %v)", session, got[ids[session]], lead, got)
			}
		}
	}
	want(placed(), ids["lead-2"])
	var pin sql.NullString
	if err := s.db.QueryRow(`SELECT lead_session FROM agents WHERE id='lead'`).Scan(&pin); err != nil || pin.Valid {
		t.Fatalf("drawing pinned a lead: %v %v", pin, err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET online=1 WHERE id=?`, ids["lead-3"]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='lead'`, ids["lead-3"]); err != nil {
		t.Fatal(err)
	}
	want(placed(), ids["lead-3"])
}
