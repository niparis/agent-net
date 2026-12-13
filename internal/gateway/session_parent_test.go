package gateway

import (
	"database/sql"
	"fmt"
	"strings"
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

// countingLeadDB records every read the lead lookup makes.
type countingLeadDB struct {
	q       leadDB
	queries []string
	args    [][]any
}

func (c *countingLeadDB) note(query string, args []any) {
	c.queries = append(c.queries, query)
	c.args = append(c.args, args)
}

func (c *countingLeadDB) QueryRow(query string, args ...any) *sql.Row {
	c.note(query, args)
	return c.q.QueryRow(query, args...)
}

func (c *countingLeadDB) Query(query string, args ...any) (*sql.Rows, error) {
	c.note(query, args)
	return c.q.Query(query, args...)
}

type leadCase struct {
	name, session, lead string
	queries             int
}

// leadLoadStore is 50 Repos, 50 lead Agents and 100 sessions, a lead and a
// member in each Repo. Repo 49's Agent has no pin and no online session, so it
// is a leading Agent the other lookups must not pay for.
func leadLoadStore(t testing.TB) (*Store, []leadCase) {
	t.Helper()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	agent := func(id, role string) {
		exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES(?,?,?,0,0)`, id, id, role)
	}
	session := func(id, harness, agent, repo, worker string, online int) {
		exec(`INSERT INTO sessions(id,node_id,harness,native_id,name,last_seen,online,agent_id,repo_id,worker) VALUES(?,?,?,?,?,1,?,NULLIF(?,''),NULLIF(?,''),?)`,
			id, node, harness, id, id, online, agent, repo, worker)
	}
	for i := range 50 {
		a, repo := fmt.Sprintf("agent-%02d", i), fmt.Sprintf("repo-%02d", i)
		lead, member := fmt.Sprintf("lead-%02d", i), fmt.Sprintf("member-%02d", i)
		agent(a, "architect")
		exec(`INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(?,?,0,0,?)`, repo, repo, a)
		online := 1
		if i == 49 {
			online = 0
		}
		session(lead, "claude", a, repo, "", online)
		session(member, "claude", "", repo, "", online)
		if i != 49 {
			exec(`UPDATE agents SET lead_session=? WHERE id=?`, lead, a)
		}
	}
	agent("merger-03", "merger")
	exec(`UPDATE sessions SET agent_id='merger-03' WHERE id='member-03'`)
	exec(`UPDATE sessions SET worker=json_object('owner','member-01') WHERE id='member-06'`)
	// Agent 04 leads Repo 04 and its lead session works in Repo 05.
	exec(`UPDATE sessions SET repo_id='repo-05' WHERE id='lead-04'`)
	exec(`UPDATE repos SET lead_agent_id=NULL WHERE id='repo-07'`)
	agent("away", "architect")
	exec(`UPDATE sessions SET agent_id='away',online=0 WHERE id='member-12'`)
	for key, id := range map[string]string{"cto_session": "member-10", chiefSessionKey: "member-11"} {
		exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES(?,?,0)`, key, id)
	}
	session("owner-row", protocol.OwnerHarness, "", "repo-08", "", 1)
	return s, []leadCase{
		{"root", "owner-row", "", 1},
		{"CTO", "member-10", "", 1},
		{"chief", "member-11", "", 1},
		{"member", "member-01", "lead-01", 2},
		{"offline member", "member-12", "lead-12", 2},
		{"own-repo lead", "lead-02", "member-10", 2},
		{"merger", "member-03", "lead-03", 2},
		{"unled repo", "member-07", "member-10", 2},
		{"worker", "member-06", "lead-01", 3},
		{"cross-repo lead", "lead-04", "member-10", 3},
		{"drawn lead", "lead-49", "member-10", 3},
		{"member of a drawn lead", "member-49", "lead-49", 3},
	}
}

// The lead lookup runs inside the writer transaction of every send, so it is a
// few indexed reads, whatever the size of the store.
func TestSessionLeadQQueryCountAndPlan(t *testing.T) {
	t.Parallel()
	s, cases := leadLoadStore(t)
	check := func(label string, q leadDB) {
		for _, c := range cases {
			counted := &countingLeadDB{q: q}
			lead, err := sessionLeadQ(counted, c.session)
			if err != nil || lead != c.lead {
				t.Errorf("%s %s: lead = %q %v, want %q", label, c.name, lead, err, c.lead)
			}
			if len(counted.queries) > c.queries {
				t.Errorf("%s %s: %d queries, want at most %d", label, c.name, len(counted.queries), c.queries)
			}
			for i, query := range counted.queries {
				for _, step := range queryPlan(t, q, query, counted.args[i]) {
					// Two rare reads have no index to use: whether an Agent
					// leads anything (repos.lead_agent_id) and a drawn lead
					// (sessions.agent_id).
					if step == "SCAN r" && strings.Contains(query, leadingAgentsSQL) || step == "SCAN s" && query == drawnLeadSQL {
						continue
					}
					if strings.HasPrefix(step, "SCAN ") && step != "SCAN CONSTANT ROW" {
						t.Errorf("%s %s: %s in %s", label, c.name, step, query)
					}
				}
			}
		}
	}
	check("database", s.db)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	check("transaction", tx)
}

func queryPlan(t *testing.T, q leadDB, query string, args []any) []string {
	t.Helper()
	rows, err := q.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func BenchmarkSessionLeadQ(b *testing.B) {
	s, cases := leadLoadStore(b)
	for _, c := range cases {
		b.Run(strings.ReplaceAll(c.name, " ", "-"), func(b *testing.B) {
			for b.Loop() {
				if _, err := sessionLeadQ(s.db, c.session); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Every reader of a session's lead takes the one answer (decision 0205),
// including for an archived or replaced lead pin, which no reader shows.
func TestLeadResolverParityAcrossCallers(t *testing.T) {
	t.Parallel()
	for _, gone := range []string{`replaced_by='s_gone'`, `archived_at=1`} {
		t.Run(gone, func(t *testing.T) {
			t.Parallel()
			testLeadResolverParity(t, gone)
		})
	}
}

func testLeadResolverParity(t *testing.T, gone string) {
	r := newPlaceRig(t)
	s := r.s
	node := mustNode(t, s, r.lead)
	session := func(native, project, agent string) string {
		t.Helper()
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Name: native,
			Repo: protocol.RepoInfo{Root: "/w/" + project, Project: project}})
		if err != nil {
			t.Fatal(err)
		}
		if agent != "" {
			mustExec(t, s, `UPDATE sessions SET agent_id=? WHERE id=?`, agent, id)
		}
		return id
	}
	second := session("second", "other", "other")
	merger := session("merger", "demo", "")
	registerMerger(t, s.db, "demo", node, merger)
	mustExec(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES('demo-merger','demo-merger','merger',0,0)`)
	mustExec(t, s, `UPDATE sessions SET agent_id='demo-merger' WHERE id=?`, merger)
	worker := func(native, caller string) string {
		id := session(native, "demo", "demo")
		mustExec(t, s, `UPDATE sessions SET worker=json_object('owner',?) WHERE id=?`, caller, id)
		return id
	}
	ofMember, ofLead := worker("of-member", r.member), worker("of-lead", r.lead)
	chief := session("chief", "demo", "demo")
	mustExec(t, s, `INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES(?,?,0)`, chiefSessionKey, chief)
	unled := session("unled", "idle", "demo")
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "idle"}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	stranger := session("stranger", "stranger-repo", "")
	// The lead of Repo outside works in Repo demo.
	mustExec(t, s, `UPDATE sessions SET repo_id='demo' WHERE id=?`, r.outside)

	cardLead := func() string {
		t.Helper()
		g, err := s.GraphForRefWithPlaces(&protocol.GraphRef{Kind: "repo", ID: "demo"}, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range g.Nodes {
			if n.Ref != nil && n.Ref.Kind == "repo" && n.Ref.ID == "demo" && n.Place != nil {
				return n.Place.RepoLead
			}
		}
		t.Fatalf("no place on Repo demo: %+v", g.Nodes)
		return ""
	}
	// pin is the live lead pin of Repo demo's lead Agent, or "" with none.
	check := func(pin string, want map[string]string) {
		t.Helper()
		agents, err := s.Agents(protocol.QueryAgents{})
		if err != nil {
			t.Fatal(err)
		}
		tree := map[string]string{}
		for _, a := range agents {
			tree[a.SessionID] = a.Parent
		}
		for id, lead := range want {
			name := sessionLabel(s.db, id)
			isWorker := id == ofMember || id == ofLead
			underRepoLead := lead != "" && lead != r.cto
			if got, err := sessionLeadQ(s.db, id); err != nil || got != lead {
				t.Errorf("%s: sessionLeadQ = %q %v, want %q", name, got, err, lead)
			}
			if tree[id] != lead {
				t.Errorf("%s: tree parent = %q, want %q", name, tree[id], lead)
			}

			tx, err := s.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			m := protocol.Message{From: stranger, To: id, Type: protocol.TypeRequest, Body: "hi"}
			_, err = routeLead(tx, &m, s.now(), func(string) (int64, bool) { return 0, false })
			tx.Rollback()
			to := id
			if underRepoLead && pin == lead && !isWorker && id != merger && id != chief {
				to = lead
			}
			if err != nil || m.To != to {
				t.Errorf("%s: routed to %q %v, want %q", name, m.To, err, to)
			}

			member, _, err := s.memberLead(id)
			wantMember := ""
			if underRepoLead && !isWorker && id != merger {
				wantMember = sessionLabel(s.db, lead)
			}
			if err != nil || member != wantMember {
				t.Errorf("%s: memberLead = %q %v, want %q", name, member, err, wantMember)
			}

			text, err := s.placeText(id)
			if err != nil {
				t.Fatal(err)
			}
			says := "Your lead: " + sessionLabel(s.db, lead) + "."
			switch {
			case id == r.cto:
				says = ""
			case id == chief:
				says = "You report to the owner."
			case id == ofMember:
				says = "Your caller: " + sessionLabel(s.db, r.member) + "."
			case id == ofLead:
				says = "Your caller: " + sessionLabel(s.db, r.lead) + "."
			case lead == r.cto:
				says = "Your lead: the CTO."
			}
			if says == "" && text != "" || !strings.Contains(text, says) {
				t.Errorf("%s: place text %q, want %q", name, text, says)
			}

			ask, asks, err := askLeadIn(s.db, id)
			if wantAsk := underRepoLead && !isWorker; err != nil || asks != wantAsk || wantAsk && ask.leadSession != lead {
				t.Errorf("%s: askLeadIn = %+v %v %v, want lead %q", name, ask, asks, err, lead)
			}
			if lead != "" {
				if _, ok, err := orderAbove(s.db, lead, id, s.now()); err != nil || !ok {
					t.Errorf("%s: its lead may not give it orders: %v", name, err)
				}
			}
			if _, ok, err := orderAbove(s.db, stranger, id, s.now()); err != nil || ok {
				t.Errorf("%s: a stranger may give it orders: %v", name, err)
			}
			if _, ok, err := ctoMayAskQ(s.db, id); err != nil || ok != (!isWorker && (id == chief || lead == r.cto)) {
				t.Errorf("%s: CTO send gate = %v %v", name, ok, err)
			}
		}
	}

	check(r.lead, map[string]string{
		r.member: r.lead, r.lead: r.cto, r.outside: r.cto, second: r.lead, merger: r.lead,
		ofMember: r.lead, ofLead: r.lead, chief: "", r.cto: "", unled: r.cto,
	})
	if got := cardLead(); got != "forge-lead" {
		t.Errorf("card lead = %q, want the pinned session", got)
	}

	// The pin is now archived or replaced, and another session of the lead
	// Agent is online: nothing is drawn, and the members sit under the CTO.
	mustExec(t, s, `UPDATE sessions SET `+gone+` WHERE id=?`, r.lead)
	mustExec(t, s, `UPDATE agents SET lead_session=? WHERE id='other'`, r.lead)
	check("", map[string]string{r.member: r.cto, second: r.cto, merger: r.cto, unled: r.cto})
	if got := cardLead(); got == "forge-lead" {
		t.Error("card shows a lead pin that leads nothing")
	}

	// With every session of the lead Agent offline, one is drawn as the lead.
	mustExec(t, s, `UPDATE sessions SET online=0 WHERE agent_id='other'`)
	check("", map[string]string{r.member: second, second: r.cto, merger: second, ofMember: second})
	if got := cardLead(); got == "forge-lead" {
		t.Error("card shows a lead pin that leads nothing")
	}
}
