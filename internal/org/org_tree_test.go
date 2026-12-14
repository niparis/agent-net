package org

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// The org tree, the Sessions placement rule, scopes, lead keeping, lead routing
// and the tree self-check, each on a standalone store.

func execSQL(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func addNode(t *testing.T, s *Store) {
	t.Helper()
	execSQL(t, s, `INSERT OR IGNORE INTO nodes(id,hostname,os,token_hash,created_at,seen_at,version) VALUES('n1','host-1','linux','token-n1',0,0,'v0.0.0')`)
}

func addRepo(t *testing.T, s *Store, id, lead, merger string) {
	t.Helper()
	execSQL(t, s, `INSERT INTO repos(id,display_name,created_at,updated_at,archived,lead_agent_id,merger_session) VALUES(?,?,0,0,0,?,?)`, id, id, lead, merger)
}

// addSession writes a lasting session. seen is the last_seen and last_active
// stamp, in nanoseconds.
func addSession(t *testing.T, s *Store, id, harness, agent, repo, worker string, online bool, seen int64) {
	t.Helper()
	addNode(t, s)
	execSQL(t, s, `INSERT INTO sessions(id,node_id,harness,native_id,name,cwd,last_seen,online,worker,agent_id,repo_id,started_by)
		VALUES(?,'n1',?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),'owner')`, id, harness, "native-"+id, id, "/code/"+repo, seen, BoolInt(online), worker, agent, repo)
	if _, err := s.db.Exec(`UPDATE sessions SET last_active=? WHERE id=?`, seen, id); err != nil {
		t.Fatal(err)
	}
}

func pinLead(t *testing.T, s *Store, agent, session string) {
	t.Helper()
	execSQL(t, s, `UPDATE agents SET lead_session=? WHERE id=?`, session, agent)
}

func hasScope(rows []protocol.Scope, node string) bool {
	for _, row := range rows {
		if row.Node == node {
			return true
		}
	}
	return false
}

func scopeNote(rows []protocol.Scope, kind, over string) string {
	for _, row := range rows {
		if row.Kind == kind && row.Over == over {
			return row.Note
		}
	}
	return ""
}

func TestOrgTreeParentsAndPlaceIndex(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	execSQL(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES
		('demo','Demo','',0,0),('other','Other','',0,0),
		('m1','Member','',0,0),('demo-merger','Demo merger','merger',0,0)`)
	addRepo(t, s, "demo", "demo", "s_merge")
	addRepo(t, s, "other", "other", "")
	addSession(t, s, "s_demo", "claude", "demo", "demo", "", true, 10)
	addSession(t, s, "s_other", "claude", "other", "other", "", true, 11)
	addSession(t, s, "s_merge", "claude", "demo-merger", "demo", "", true, 12)
	// The member's newest session is in other, so that Repo gives its lead.
	addSession(t, s, "s_m1_demo", "claude", "m1", "demo", "", true, 20)
	addSession(t, s, "s_m1_other", "claude", "m1", "other", "", true, 30)
	pinLead(t, s, "demo", "s_demo")
	pinLead(t, s, "other", "s_other")
	pinLead(t, s, "demo-merger", "s_merge")

	parents, err := AgentParentsQ(s.db)
	must(t, err)
	want := map[string]string{"cto": protocol.OrgRoot, "demo": "cto", "other": "cto", "m1": "other", "demo-merger": "demo"}
	for id, parent := range want {
		if parents[id] != parent {
			t.Errorf("parent of %s = %q, want %q", id, parents[id], parent)
		}
	}

	byRef := map[protocol.GraphRef]*protocol.Node{}
	for _, id := range []string{"cto", "demo", "other", "m1", "demo-merger"} {
		byRef[protocol.GraphRef{Kind: "agent", ID: id}] = &protocol.Node{}
	}
	must(t, s.AddOrgTree(byRef))
	if got := byRef[protocol.GraphRef{Kind: "agent", ID: "m1"}].ReportsTo; got != "other" {
		t.Errorf("member ReportsTo = %q, want other", got)
	}
	if lead := byRef[protocol.GraphRef{Kind: "agent", ID: "demo"}].LeadSession; lead == nil || lead.ID != "s_demo" {
		t.Errorf("demo lead session = %+v, want s_demo", lead)
	}

	repos, agents, err := s.RepoAgents()
	must(t, err)
	idx, err := s.BuildPlaceIndex(repos, agents)
	must(t, err)
	place, ok := idx.place(protocol.GraphRef{Kind: "agent", ID: "m1"}, "", "")
	if !ok {
		t.Fatal("no place for the member")
	}
	if place.Repo != "other" || place.ReportsTo != "s_other" {
		t.Errorf("member place = %+v, want repo other under s_other", place)
	}

	must(t, s.EnableGraphRefs())
	if _, err = s.GraphForRoot(nil, "nope"); err == nil {
		t.Fatal("GraphForRoot accepted an unknown root")
	} else {
		var rej Rejection
		if !errors.As(err, &rej) {
			t.Fatalf("unknown root error has type %T, want Rejection", err)
		}
	}
}

func TestMergeRuleUsesResolvedRepo(t *testing.T) {
	// An uncharted project has a Project name but no Repo. The merge rule is
	// resolved by the Repo, so it reads the network value, not a repo row.
	snap := settings.Snapshot{Values: []settings.Value{
		{Key: "delivery.merge_authority", Level: "network", Scope: "network", Value: json.RawMessage(`"full"`)},
		{Key: "delivery.merge_authority", Level: "repo", Scope: "uncharted", Value: json.RawMessage(`"ask"`)},
	}}
	s := newTestStore(t, StoreDeps{
		Agent: func(string) (protocol.AgentView, bool, error) {
			return protocol.AgentView{SessionID: "s1"}, true, nil
		},
		ResolveSessionContext: func(string) (SessionContext, error) {
			return SessionContext{Project: "uncharted", Repo: "", Settings: snap}, nil
		},
	})
	authority, _, err := s.MergeRuleForSession("s1")
	must(t, err)
	if authority != protocol.MergeFull {
		t.Fatalf("merge authority = %q, want the network value resolved by the empty Repo", authority)
	}
}

func TestSessionParentAndOrderAuthority(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	execSQL(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES
		('p','Project lead','',0,0),('m','Member','',0,0)`)
	addRepo(t, s, "p", "p", "")
	addSession(t, s, "s_lead", "claude", "p", "p", "", true, 10)
	addSession(t, s, "s_m", "claude", "m", "p", "", true, 11)
	addSession(t, s, "s_w", "claude", "m", "p", `{"id":"w1","owner":"s_m"}`, true, 12)
	pinLead(t, s, "p", "s_lead")

	rows := []protocol.AgentView{{SessionID: "s_w", AgentID: "m", RepoContext: "p", Worker: &protocol.WorkerInfo{Owner: "s_m"}}}
	must(t, FillPlacement(s.db, rows))
	if rows[0].Parent != "s_lead" || rows[0].NoParent != "" {
		t.Errorf("worker parent = (%q, %q), want the repo lead", rows[0].Parent, rows[0].NoParent)
	}
	if rows[0].Worker == nil || rows[0].Worker.Owner != "s_m" {
		t.Errorf("worker caller = %+v, want s_m kept", rows[0].Worker)
	}

	i, ok, err := SessionLeadInfoQ(s.db, "s_w")
	must(t, err)
	if !ok || i.Lead != "s_lead" || i.Worker != "s_m" {
		t.Fatalf("worker info = %+v, ok=%v, want lead s_lead and caller s_m", i, ok)
	}

	now := time.Unix(1_700_000_000, 0)
	if above, ok, err := OrderAbove(s.db, "s_lead", "s_w", now); err != nil || !ok {
		t.Errorf("lead over its member's worker = %v %v, want an order", ok, err)
	} else if above.Lead == "" {
		t.Error("order note has no lead name")
	}
	if _, ok, err := OrderAbove(s.db, "s_m", "s_lead", now); err != nil || ok {
		t.Errorf("member over its lead = %v %v, want no order", ok, err)
	}

	tx, err := s.db.Begin()
	must(t, err)
	defer tx.Rollback()
	m := protocol.Message{From: "s_lead", To: "s_w", Type: protocol.TypeRequest, Body: "ship it"}
	if note, err := s.CheckOrderFlag(tx, &m); err != nil || note != "" || !m.IsOrder {
		t.Errorf("order flag = %q order=%v err=%v, want a checked order", note, m.IsOrder, err)
	}
	reply := protocol.Message{From: "s_m", To: "s_lead", Type: protocol.TypeReply, Body: "done"}
	if note, err := s.CheckOrderFlag(tx, &reply); err != nil || !strings.Contains(note, "reply is advice") || reply.IsOrder {
		t.Errorf("reply order flag = %q order=%v err=%v, want advice", note, reply.IsOrder, err)
	}

	order := protocol.Message{From: "s_lead", To: "s_w", Type: protocol.TypeRequest, IsOrder: true}
	if note, err := AuthorityNoteFor(s.db, order, now); err != nil || note != protocol.OrderNote(protocol.OrderInfo{Lead: "s_lead", Above: "the owner", Name: "p"}) {
		t.Errorf("order note = %q %v, want the order label", note, err)
	}
	advice := protocol.Message{From: "s_lead", To: "s_w", Type: protocol.TypeReply}
	if note, err := AuthorityNoteFor(s.db, advice, now); err != nil || note != protocol.AdviceNote {
		t.Errorf("reply note = %q %v, want the advice label", note, err)
	}
}

func TestScopesLifecycleAndUndo(t *testing.T) {
	wrote := 0
	s := newTestStore(t, StoreDeps{CharterWrote: func(err error) error {
		if err == nil {
			wrote++
		}
		return err
	}})
	must(t, s.EnableGraphRefs())
	execSQL(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES('a1','A1','',0,0),('a2','A2','',0,0)`)
	addRepo(t, s, "r1", "a1", "")
	addRepo(t, s, "r2", "a2", "")

	q := protocol.ScopeSetRequest{Node: "a1", Kind: protocol.ScopeMerge, Over: "repo:r1", Note: "first"}
	row, err := s.SetScope(q, "owner", false)
	must(t, err)
	if row.Note != "first" || wrote != 1 {
		t.Fatalf("set scope = %+v wrote=%d, want first and one write", row, wrote)
	}
	if _, err = s.SetScope(q, "owner", true); err != nil {
		t.Fatal(err)
	}
	if wrote != 1 {
		t.Fatalf("a validate-only write called CharterWrote %d times, want 1", wrote)
	}

	scopes, err := s.NodeScopes("a1")
	must(t, err)
	if len(scopes) != 1 || scopes[0].Note != "first" {
		t.Fatalf("node scopes = %+v, want the one scope", scopes)
	}
	all, err := s.AllScopes()
	must(t, err)
	if !hasScope(all, "a1") {
		t.Fatalf("all scopes = %+v, want the new a1 scope", all)
	}
	withRepos, repos, err := s.ScopesWithRepos("a1")
	must(t, err)
	if len(withRepos) != 1 {
		t.Fatalf("scopes with repos = %+v, want the one scope", withRepos)
	}
	if _, err = s.SetScope(protocol.ScopeSetRequest{Node: "a1", Kind: protocol.ScopePermissions, Over: "agent:a2", Note: "ask"}, "owner", false); err != nil {
		t.Fatal(err)
	}
	_, repos, err = s.ScopesWithRepos("a1")
	must(t, err)
	if len(repos["agent:a2"]) != 1 || repos["agent:a2"][0] != "r2" {
		t.Fatalf("agent scope repos = %+v, want r2", repos)
	}

	// An update to the note is one history row, and undo reverses it.
	update := q
	update.Note = "second"
	_, err = s.SetScope(update, "owner", false)
	must(t, err)
	var id int64
	must(t, s.db.QueryRow(`SELECT MAX(id) FROM graph_history WHERE type='scope'`).Scan(&id))
	must(t, s.GraphUndo(id, "owner"))
	scopes, err = s.NodeScopes("a1")
	must(t, err)
	if note := scopeNote(scopes, protocol.ScopeMerge, "repo:r1"); note != "first" {
		t.Fatalf("after undo scopes = %+v, want the first note back", scopes)
	}
	// The same history entry cannot be undone twice: the scope moved on.
	err = s.GraphUndo(id, "owner")
	var rej Rejection
	if err == nil || !errors.As(err, &rej) {
		t.Fatalf("stale undo = %v, want a refusal", err)
	}

	// Removing a scope is undone by restoring its history row.
	if _, err = s.RemoveScope(update, "owner", false); err != nil {
		t.Fatal(err)
	}
	must(t, s.db.QueryRow(`SELECT MAX(id) FROM graph_history WHERE type='scope'`).Scan(&id))
	must(t, s.GraphUndo(id, "owner"))
	scopes, err = s.NodeScopes("a1")
	must(t, err)
	if note := scopeNote(scopes, protocol.ScopeMerge, "repo:r1"); note != "first" {
		t.Fatalf("after undo of the remove scopes = %+v, want the scope back", scopes)
	}

	bad := []protocol.ScopeSetRequest{
		{Node: "a1", Kind: "nonsense", Over: "repo:r1"},
		{Node: "a1", Kind: protocol.ScopeMerge, Over: "repo:ghost"},
		{Node: "ghost", Kind: protocol.ScopeMerge, Over: "repo:r1"},
	}
	for _, q := range bad {
		if _, err := s.SetScope(q, "owner", false); err == nil || !errors.As(err, &rej) {
			t.Errorf("SetScope(%+v) = %v, want a refusal", q, err)
		}
	}
	if _, err := s.SetScope(q, "session", false); err == nil || !errors.As(err, &rej) {
		t.Errorf("a non-owner scope write = %v, want a refusal", err)
	}
	if _, err := s.RemoveScope(protocol.ScopeSetRequest{Node: "a1", Kind: protocol.ScopeMerge, Over: "repo:r1"}, "owner", false); err != nil {
		t.Fatalf("remove the scope: %v", err)
	}
	if _, err := s.RemoveScope(protocol.ScopeSetRequest{Node: "a1", Kind: protocol.ScopeMerge, Over: "repo:r1"}, "owner", false); err == nil || !errors.As(err, &rej) {
		t.Errorf("removing a missing scope = %v, want a refusal", err)
	}
}

func addFolderGoneColumn(t *testing.T, s *Store) {
	t.Helper()
	execSQL(t, s, `ALTER TABLE sessions ADD COLUMN folder_gone_at INTEGER NOT NULL DEFAULT 0`)
}

func TestKeepLeadAndFolderGone(t *testing.T) {
	var logs []string
	s := newTestStore(t, StoreDeps{Logf: func(event string, kv ...any) {
		logs = append(logs, logLine(event, kv...))
	}})
	addFolderGoneColumn(t, s)
	execSQL(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES('p','Project','',0,0),('m','Member','',0,0)`)
	addRepo(t, s, "p", "p", "")
	addSession(t, s, "s_old", "claude", "p", "p", "", true, 10)
	addSession(t, s, "s_new", "claude", "p", "p", "", true, 20)
	addSession(t, s, "s_member", "claude", "m", "p", "", true, 5)
	execSQL(t, s, `UPDATE sessions SET owner_used_at=1 WHERE id='s_old'`)
	execSQL(t, s, `UPDATE sessions SET owner_used_at=2 WHERE id='s_new'`)

	// An Agent that leads the Repo pins its live session, using the one the
	// owner used last, then the oldest.
	must(t, s.KeepLeadTx(s.db, "p"))
	var pin string
	must(t, s.db.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id='p'`).Scan(&pin))
	if pin != "s_new" {
		t.Fatalf("pinned %q, want the session the owner used last", pin)
	}
	// An Agent that leads nothing keeps no lead session.
	execSQL(t, s, `UPDATE repos SET lead_agent_id=NULL WHERE id='p'`)
	must(t, s.KeepLeadTx(s.db, "p"))
	must(t, s.db.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id='p'`).Scan(&pin))
	if pin != "" {
		t.Fatalf("pin %q after the Repo lost its lead, want none", pin)
	}

	// A lead whose folder is gone moves to a live member session of its Repo.
	execSQL(t, s, `UPDATE repos SET lead_agent_id='p' WHERE id='p'`)
	addSession(t, s, "s_gone", "claude", "p", "p", "", false, 30)
	execSQL(t, s, `UPDATE sessions SET folder_gone_at=99 WHERE id='s_gone'`)
	pinLead(t, s, "p", "s_gone")
	leads, err := s.OfflineLeads("n1")
	must(t, err)
	if len(leads) != 1 || leads[0].SessionID != "s_gone" || !leads[0].FolderGone {
		t.Fatalf("offline leads = %+v, want the gone one", leads)
	}
	logs = nil
	// The report acts on a change: the session's folder is not marked gone
	// yet, and this report is what marks it.
	execSQL(t, s, `UPDATE sessions SET folder_gone_at=0 WHERE id='s_gone'`)
	execSQL(t, s, `UPDATE sessions SET online=0 WHERE id IN ('s_old','s_new')`)
	must(t, s.ReportLeadFolders("n1", map[string]bool{"s_gone": true}))
	must(t, s.db.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id='p'`).Scan(&pin))
	if pin != "s_member" {
		t.Fatalf("pin %q after the folder went, want the live member session", pin)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "lead.moved") || !strings.Contains(logs[0], "folder_gone") {
		t.Fatalf("logs = %v, want one lead.moved with reason folder_gone", logs)
	}

	// A session that is not an agy main conversation is refused.
	addSession(t, s, "s_sub", "agy", "p", "p", "", true, 40)
	err = s.ArchiveSubagentSession("n1", "ghost")
	var rej Rejection
	if err == nil || !errors.As(err, &rej) {
		t.Fatalf("archive of an unknown session = %v, want a refusal", err)
	}
	if err = s.ArchiveSubagentSession("n2", "s_sub"); err == nil || !errors.As(err, &rej) {
		t.Fatalf("archive from another machine = %v, want a refusal", err)
	}
	addSession(t, s, "s_claude", "claude", "p", "p", "", true, 41)
	if err = s.ArchiveSubagentSession("n1", "s_claude"); err == nil || !errors.As(err, &rej) {
		t.Fatalf("archive of a claude session = %v, want a refusal", err)
	}
	pinLead(t, s, "p", "s_sub")
	must(t, s.ArchiveSubagentSession("n1", "s_sub"))
	must(t, s.db.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id='p'`).Scan(&pin))
	if pin == "s_sub" || pin == "" {
		t.Fatalf("pin %q after the lead was archived, want another live session", pin)
	}
}

func logLine(event string, kv ...any) string {
	line := event
	for i := 0; i+1 < len(kv); i += 2 {
		line += " " + fmt.Sprint(kv[i]) + "=" + fmt.Sprint(kv[i+1])
	}
	return line
}

func TestLeadRouteAndAddressResolution(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := newTestStore(t, StoreDeps{
		ResolveRoleAddress: func(q Querier, recipient string) (string, bool, error) {
			if recipient == "cto" {
				return "s_cto", true, nil
			}
			return "", false, nil
		},
	})
	execSQL(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES
		('demo','Demo','',0,0),('m','Member','',0,0),('x','Other','',0,0)`)
	addRepo(t, s, "demo", "demo", "")
	addRepo(t, s, "other", "x", "")
	addSession(t, s, "s_demo", "claude", "demo", "demo", "", true, 10)
	addSession(t, s, "s_demo2", "claude", "demo", "demo", "", true, 11)
	addSession(t, s, "s_m", "claude", "m", "demo", "", true, 12)
	addSession(t, s, "s_out", "claude", "x", "other", "", true, 13)
	pinLead(t, s, "demo", "s_demo")

	routed := func(from, to, typ string) (protocol.Message, string, error) {
		tx, err := s.db.Begin()
		must(t, err)
		defer tx.Rollback()
		m := protocol.Message{From: from, To: to, Type: typ, Body: "hello"}
		note, err := s.RouteLead(tx, &m, now, func(string) (int64, bool) { return 0, false })
		return m, note, err
	}

	// A request from outside the Repo goes to the Repo's lead session.
	m, note, err := routed("s_out", "s_m", protocol.TypeRequest)
	must(t, err)
	if m.To != "s_demo" || !strings.Contains(note, "Redirected to Demo") {
		t.Fatalf("outside request routed to %q (%q), want the lead", m.To, note)
	}
	// A request from inside the Repo stays with its member.
	m, note, err = routed("s_demo", "s_m", protocol.TypeRequest)
	must(t, err)
	if m.To != "s_m" || note != "" {
		t.Fatalf("same-Repo request routed to %q (%q), want as addressed", m.To, note)
	}
	// A reply always reaches the session it answers.
	m, _, err = routed("s_out", "s_m", protocol.TypeReply)
	must(t, err)
	if m.To != "s_m" {
		t.Fatalf("reply routed to %q, want the addressed member", m.To)
	}
	// A waiting lead gives way to its other live session.
	execSQL(t, s, `UPDATE sessions SET waiting='user' WHERE id='s_demo'`)
	m, note, err = routed("s_out", "s_m", protocol.TypeRequest)
	must(t, err)
	if m.To != "s_demo2" || !strings.Contains(m.Body, "waiting for its user") {
		t.Fatalf("waiting lead routed to %q (%q), want the fallback session", m.To, m.Body)
	}
	execSQL(t, s, `UPDATE sessions SET waiting='' WHERE id='s_demo'`)

	// A lead out of quota delivers as addressed with the quota note.
	tx, err := s.db.Begin()
	must(t, err)
	defer tx.Rollback()
	m = protocol.Message{From: "s_out", To: "s_m", Type: protocol.TypeRequest, Body: "hello"}
	note, err = s.RouteLead(tx, &m, now, func(string) (int64, bool) { return now.Unix() + 3600, true })
	must(t, err)
	if m.To != "s_m" || note != LeadNoQuotaNote(now.Unix()+3600) {
		t.Fatalf("out-of-quota route = %q (%q), want as addressed with the quota note", m.To, note)
	}

	// Addresses: a repo address picks the lead, a session name picks itself,
	// and a role address is resolved before either.
	if got, err := s.ResolveLeadAddress("repo:demo"); err != nil || got != "s_demo" {
		t.Errorf("repo:demo = %q %v, want s_demo", got, err)
	}
	if got, err := s.ResolveLeadAddress("s_m"); err != nil || got != "s_m" {
		t.Errorf("session name  = %q %v, want s_m", got, err)
	}
	if got, err := s.ResolveLeadAddress("cto"); err != nil || got != "s_cto" {
		t.Errorf("role cto = %q %v, want s_cto", got, err)
	}
	if got, err := s.ResolveLeadAddress("ghost"); err == nil {
		t.Errorf("ghost resolved to %q, want a refusal", got)
	}
	tx2, err := s.db.Begin()
	must(t, err)
	defer tx2.Rollback()
	if err = ValidateLeadAddress(tx2, "repo:demo", "s_demo", now); err != nil {
		t.Errorf("valid lead address = %v, want ok", err)
	}
	var rej Rejection
	if err = ValidateLeadAddress(tx2, "repo:demo", "s_m", now); err == nil || !errors.As(err, &rej) {
		t.Errorf("stale lead address = %v, want a refusal", err)
	}
}

func TestTreeSelfCheckDedup(t *testing.T) {
	var logs []string
	var clock time.Time
	s := newTestStore(t, StoreDeps{
		Now: func() time.Time { return clock },
		Logf: func(event string, kv ...any) {
			logs = append(logs, logLine(event, kv...))
		},
	})
	addFolderGoneColumn(t, s)
	clock = time.Unix(1_700_000_000, 0)
	execSQL(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES
		('shop','Shop','',0,0),('idle','Idle','',0,0)`)
	addRepo(t, s, "shop", "shop", "")
	addSession(t, s, "s_shop", "claude", "shop", "shop", "", true, 100)
	pinLead(t, s, "shop", "s_shop")
	// I1: idle leads nothing but keeps a lead session.
	addSession(t, s, "s_idle", "claude", "idle", "", "", true, 101)
	pinLead(t, s, "idle", "s_idle")
	// I2: another live session holds the lead Agent.
	addSession(t, s, "s_dup", "claude", "shop", "shop", "", true, 102)
	// I3: a worker stays under an archived starter.
	addSession(t, s, "s_starter", "claude", "shop", "shop", "", true, 103)
	execSQL(t, s, `UPDATE sessions SET archived_at=1 WHERE id='s_starter'`)
	addSession(t, s, "s_worker", "claude", "", "shop", `{"id":"w","owner":"s_starter"}`, true, 104)
	// I4: an offline session of a lead Agent is past the retention.
	addSession(t, s, "s_old", "claude", "shop", "shop", "", false, 0)

	found, err := s.TreeViolations(clock)
	must(t, err)
	want := []string{"I1 idle", "I2 s_dup", "I3 s_worker", "I4 s_old"}
	var got []string
	for _, v := range found {
		got = append(got, v.Rule+" "+v.ID)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("violations = %v, want %v", got, want)
	}

	logs = nil
	must2 := func() {
		if _, err := s.CheckTree(); err != nil {
			t.Fatal(err)
		}
	}
	must2()
	if len(logs) != 4 {
		t.Fatalf("first pass logged %d lines, want 4: %v", len(logs), logs)
	}
	for i, rule := range []string{"I1", "I2", "I3", "I4"} {
		if !strings.Contains(logs[i], "tree.violation") || !strings.Contains(logs[i], "rule="+rule) {
			t.Errorf("line %d = %q, want the %s cause", i, logs[i], rule)
		}
	}
	must2()
	if len(logs) != 4 {
		t.Fatalf("an unchanged pass logged again: %v", logs)
	}
	// Clearing a cause and bringing it back logs it once more.
	execSQL(t, s, `UPDATE agents SET lead_session=NULL WHERE id='idle'`)
	must2()
	execSQL(t, s, `UPDATE agents SET lead_session='s_idle' WHERE id='idle'`)
	must2()
	must2()
	if len(logs) != 5 {
		t.Fatalf("returned cause logged %d lines in all, want 5: %v", len(logs), logs)
	}
}
