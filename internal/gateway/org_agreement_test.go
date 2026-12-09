package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Every reader of a session's lead gives the same answer (decision 0205): the
// Sessions tree, the place text, the CTO send gate and message routing. The
// fixture has a Repo lead that leads two Repos, a member, a lead of its own
// Repo, a merger, a worker, the chief and the CTO.
func TestEveryReaderAgreesOnTheLead(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	s := r.s
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	merger, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "merger", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	registerMerger(t, s.db, "demo", node, merger)
	worker, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "worker", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET agent_id='demo',worker=json_object('owner',?) WHERE id=?`, r.member, worker)
	if err := s.GraphLifecycle("agent.create", protocol.GraphLifecycleRequest{Name: "chief"}, "owner", false); err != nil {
		t.Fatal(err)
	}
	chief, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "chief"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET agent_id='chief' WHERE id=?`, chief)
	mustExec(t, s, `INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES(?,?,0)`, chiefSessionKey, chief)

	// A session whose folder is a worktree of the Repo, with its own name, is
	// a member of the Repo: the Repo comes from the project, never from the
	// folder or the session name.
	worktree, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "aod", Name: "AOD Video",
		Repo: protocol.RepoInfo{Root: "/w/demo/.claude/worktrees/falklands-1914", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		r.lead:    r.cto,
		r.outside: r.cto,
		r.member:  r.lead,
		worktree:  r.lead,
		merger:    r.lead,
		worker:    r.member,
	}
	agents, err := s.Agents(protocol.QueryAgents{})
	if err != nil {
		t.Fatal(err)
	}
	tree := map[string]string{}
	for _, a := range agents {
		tree[a.SessionID] = a.Parent
	}
	for session, lead := range want {
		if got, err := sessionLeadQ(s.db, session); err != nil || got != lead {
			t.Fatalf("sessionLeadQ(%s) = %q %v, want %q", session, got, err, lead)
		}
		if tree[session] != lead {
			t.Errorf("tree parent of %s = %q, want %q", session, tree[session], lead)
		}
		text, err := s.placeText(session)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case session == worker:
			if !strings.Contains(text, "Your caller: "+sessionLabel(s.db, lead)+".") {
				t.Errorf("worker place text does not name its caller:\n%s", text)
			}
		case lead == r.cto:
			if !strings.Contains(text, "Your lead: the CTO.") {
				t.Errorf("place text of %s does not name the CTO:\n%s", session, text)
			}
		default:
			if !strings.Contains(text, "Your lead: "+sessionLabel(s.db, lead)+".") {
				t.Errorf("place text of %s does not name %s:\n%s", session, lead, text)
			}
		}
		if _, ok, err := ctoMayAskQ(s.db, session); err != nil || ok != (lead == r.cto) {
			t.Errorf("CTO send gate for %s: ok=%v %v, want %v", session, ok, err, lead == r.cto)
		}
	}
	if _, ok, err := ctoMayAskQ(s.db, chief); err != nil || !ok {
		t.Errorf("the chief may not ask the CTO: %v", err)
	}
	if text, err := s.placeText(chief); err != nil || !strings.Contains(text, "You report to the owner.") {
		t.Errorf("chief place text: %q %v", text, err)
	}
	// The hint hook names the same lead for a member and the merger.
	for _, session := range []string{r.member, merger} {
		if tl, err := s.TeamLeadFor(session); err != nil || tl.LeadSession != want[session] {
			t.Errorf("hint hook lead for %s = %+v %v, want %s", session, tl, err, want[session])
		}
	}
	// Routing: an outside request to a member goes to the member's lead.
	m, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "hello"})
	if err != nil || m.To != want[r.member] {
		t.Fatalf("an outside request to the member went to %s (%v), want its lead %s", m.To, err, want[r.member])
	}
	// The member's lead's own lead (the CTO) is inside the chain: no redirect.
	m, _, _, err = s.StoreLeadMessage(protocol.MsgSend{Sender: r.cto, Recipient: r.member, Body: "hello", FromCTO: true})
	if err != nil || m.To != r.member {
		t.Fatalf("a CTO request to the member went to %s (%v), want the member", m.To, err)
	}
}
