package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Every reader of a session's lead gives the same answer (decision 0205): the
// Sessions tree, sessionLeadQ, the place text, the CTO send gate, the hint
// hook and owner-question routing, order rights, lead waits, the member loop
// and message routing.
func TestEveryReaderAgreesOnTheLead(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	s := r.s
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	session := func(native, project, agent string) string {
		t.Helper()
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Name: native,
			Repo: protocol.RepoInfo{Root: "/w/" + project + "/.claude/worktrees/" + native, Project: project}})
		if err != nil {
			t.Fatal(err)
		}
		if agent != "" {
			if err := s.AddArchitect(agent, "owner"); err != nil && !strings.Contains(err.Error(), "exists") {
				t.Fatal(err)
			}
			mustExec(t, s, `UPDATE sessions SET agent_id=? WHERE id=?`, agent, id)
		}
		return id
	}
	var outsideLead string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='outside' AND agent_id='outside'`).Scan(&outsideLead); err != nil {
		t.Fatal(err)
	}

	merger := session("merger", "demo", "")
	registerMerger(t, s.db, "demo", node, merger)
	// A merger runs as its own Agent with the merger role (decision 0160).
	mustExec(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('demo-merger','demo-merger','merger',0,0,0)`)
	mustExec(t, s, `UPDATE sessions SET agent_id='demo-merger' WHERE id=?`, merger)
	worker := session("worker", "demo", "")
	mustExec(t, s, `UPDATE sessions SET agent_id='demo',worker=json_object('owner',?) WHERE id=?`, r.member, worker)
	// A worktree session of Repo demo with its own name and Agent.
	aod := session("AOD Video", "demo", "aod-agent")
	// One Agent with a session in two Repos: each sits under its own Repo's
	// lead.
	multiDemo := session("multi-demo", "demo", "multi")
	multiOutside := session("multi-outside", "outside", "multi")
	// Repo outside's lead session is offline: it still leads.
	mustExec(t, s, `UPDATE sessions SET online=0 WHERE id=?`, outsideLead)
	// A Repo with no lead: its session sits under the CTO.
	idle := session("idle-1", "idle", "idle-member")
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "idle"}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	// Sessions in no Repo, with and without an Agent.
	loner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "loner", Name: "loner"})
	if err != nil {
		t.Fatal(err)
	}
	stray, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "stray", Name: "stray"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET agent_id=NULL WHERE id=?`, stray)
	// The chief of staff is matched by session: another session of its
	// Agent is an ordinary member of its Repo.
	chief := session("chief", "demo", "helper")
	chiefOther := session("chief-other", "demo", "helper")
	mustExec(t, s, `INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES(?,?,0)`, chiefSessionKey, chief)
	// A sender in a Repo of its own, for routing.
	stranger := session("stranger", "stranger-repo", "stranger")

	want := map[string]string{
		r.lead:      r.cto,
		outsideLead: r.cto,
		r.member:    r.lead,
		merger:      r.lead,
		// A member's worker sits under the member's lead, not the member.
		worker:       r.lead,
		aod:          r.lead,
		multiDemo:    r.lead,
		multiOutside: outsideLead,
		idle:         r.cto,
		loner:        r.cto,
		stray:        r.cto,
		chief:        "",
		chiefOther:   r.lead,
	}
	agents, err := s.Agents(protocol.QueryAgents{})
	if err != nil {
		t.Fatal(err)
	}
	tree := map[string]string{}
	for _, a := range agents {
		tree[a.SessionID] = a.Parent
	}
	member := func(id string) bool { return want[id] != "" && want[id] != r.cto && id != worker }
	for id, lead := range want {
		name := sessionLabel(s.db, id)
		if got, err := sessionLeadQ(s.db, id); err != nil || got != lead {
			t.Errorf("%s: sessionLeadQ = %q %v, want %q", name, got, err, lead)
		}
		if tree[id] != lead {
			t.Errorf("%s: tree parent = %q, want %q", name, tree[id], lead)
		}
		text, err := s.placeText(id)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case id == chief:
			if !strings.Contains(text, "You report to the owner.") {
				t.Errorf("%s: place text %q", name, text)
			}
		case id == worker:
			// The caller stays the member that started it.
			if !strings.Contains(text, "Your caller: "+sessionLabel(s.db, r.member)+".") {
				t.Errorf("%s: place text %q", name, text)
			}
		case lead == r.cto:
			if !strings.Contains(text, "Your lead: the CTO.") {
				t.Errorf("%s: place text %q", name, text)
			}
		default:
			if !strings.Contains(text, "Your lead: "+sessionLabel(s.db, lead)+".") {
				t.Errorf("%s: place text %q", name, text)
			}
		}
		if _, ok, err := ctoMayAskQ(s.db, id); err != nil || ok != (lead == r.cto || id == chief) {
			t.Errorf("%s: CTO send gate ok=%v %v", name, ok, err)
		}
		// The hint hook and owner-question routing read the same lookup.
		tl, err := s.SessionLeadFor(id)
		if err != nil {
			t.Fatal(err)
		}
		_, _, askLead, asks, err := s.askerLead(id)
		if err != nil {
			t.Fatal(err)
		}
		waits, err := leadsOfSession(s.db, id)
		if err != nil {
			t.Fatal(err)
		}
		if member(id) {
			if tl.LeadSession != lead || !asks || askLead != lead || len(waits) != 1 || waits[0].pinned != lead {
				t.Errorf("%s: hint %q, asks %v %q, waits %+v; want %q", name, tl.LeadSession, asks, askLead, waits, lead)
			}
		} else if tl.LeadSession != "" || asks || len(waits) != 0 {
			t.Errorf("%s: not a member, but hint %q, asks %v, waits %+v", name, tl.LeadSession, asks, waits)
		}
		if lead != "" {
			if _, ok, err := orderAbove(s.db, lead, id, s.now()); err != nil || !ok {
				t.Errorf("%s: its lead %q may not give it orders: %v", name, lead, err)
			}
			// Orders go down the tree only: never back up to the lead.
			if _, ok, err := orderAbove(s.db, id, lead, s.now()); err != nil || ok {
				t.Errorf("%s may give its lead %q orders: %v", name, lead, err)
			}
		}
		// A session outside the chain never gives orders.
		if _, ok, err := orderAbove(s.db, stranger, id, s.now()); err != nil || ok {
			t.Errorf("%s: a stranger may give it orders: %v", name, err)
		}
		if member(id) && id != merger {
			view, ok, err := s.Agent(lead)
			if err != nil || !ok {
				t.Fatalf("lead view %s: %v", lead, err)
			}
			members, err := s.leadMemberSessions(view)
			if err != nil || !members[id] {
				t.Errorf("%s: missing from the member loop of %s: %v %v", name, lead, members, err)
			}
		}
		// The member loop of every other lead leaves this session out.
		for _, other := range []string{r.lead, outsideLead} {
			if other == lead {
				continue
			}
			view, ok, err := s.Agent(other)
			if err != nil || !ok {
				t.Fatalf("lead view %s: %v", other, err)
			}
			if members, err := s.leadMemberSessions(view); err != nil || members[id] {
				t.Errorf("%s: in the member loop of %s, which does not lead it: %v", name, sessionLabel(s.db, other), err)
			}
		}
	}
	// Routing: a request from outside the Repo goes to the recipient's tree
	// lead (queued for an offline one); a session whose lead is the CTO keeps
	// it.
	// The worker, the merger, the chief and a session with no Agent are
	// delivered as addressed, with no note.
	for _, id := range []string{worker, merger, chief, stray} {
		m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: stranger, Recipient: id, Body: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if m.To != id || note != "" {
			t.Errorf("%s: a request from outside went to %s with note %q, want it delivered as addressed", sessionLabel(s.db, id), m.To, note)
		}
	}
	for _, id := range []string{r.member, aod, multiDemo, multiOutside, chiefOther, r.lead, idle, loner} {
		m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: stranger, Recipient: id, Body: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		to := want[id]
		if to == r.cto {
			to = id
		}
		if m.To != to {
			t.Errorf("%s: a request from outside went to %s (%q), want %s", sessionLabel(s.db, id), m.To, note, to)
		}
	}
}

// The Graph shows one parent per Agent. An Agent with sessions in two Repos
// takes the lead of the Repo where its most recently active session works,
// as the Sessions tree places that session (decision 0205).
func TestAgentInTwoReposFollowsItsLatestSession(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	s := r.s
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("multi", "owner"); err != nil {
		t.Fatal(err)
	}
	session := func(native, project string) string {
		t.Helper()
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Name: native,
			Repo: protocol.RepoInfo{Root: "/w/" + project + "/.claude/worktrees/" + native, Project: project}})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, s, `UPDATE sessions SET agent_id='multi', online=1 WHERE id=?`, id)
		return id
	}
	inDemo, inOutside := session("multi-demo", "demo"), session("multi-outside", "outside")
	for _, tc := range []struct {
		latest, want string
	}{
		{inOutside, "outside"},
		{inDemo, "other"},
	} {
		mustExec(t, s, `UPDATE sessions SET last_active=100 WHERE id IN (?,?)`, inDemo, inOutside)
		mustExec(t, s, `UPDATE sessions SET last_active=200 WHERE id=?`, tc.latest)
		parents, err := agentParentsQ(s.db)
		if err != nil {
			t.Fatal(err)
		}
		if parents["multi"] != tc.want {
			t.Errorf("latest session in %s: Graph parent %q, want %q", sessionLabel(s.db, tc.latest), parents["multi"], tc.want)
		}
	}
}
