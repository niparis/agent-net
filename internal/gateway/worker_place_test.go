package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker sits at the bottom of the pyramid (decision 0205). It sits under
// the repo lead when a member started it, and under its caller in every other
// case. The caller stays the caller.
func TestWorkerSitsUnderTheRepoLeadNotTheMember(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	s := r.s
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	worker := func(native, caller string) string {
		t.Helper()
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Name: native,
			Repo:   protocol.RepoInfo{Root: "/w/demo/" + native, Project: "demo"},
			Worker: &protocol.WorkerInfo{ID: "w_" + native, Owner: caller}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// A session of a Repo with no lead, and one in no Repo.
	headless, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "headless", Name: "headless", Repo: protocol.RepoInfo{Root: "/w/idle", Project: "idle"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("idle-member", "owner"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET agent_id='idle-member' WHERE id=?`, headless)
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "idle"}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	loner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "loner", Name: "loner"})
	if err != nil {
		t.Fatal(err)
	}
	byMember := worker("by-member", r.member)
	for _, c := range []struct {
		name, id, parent string
	}{
		{"started by a member: under the repo lead", byMember, r.lead},
		{"started by the repo lead: under it", worker("by-lead", r.lead), r.lead},
		{"started by the CTO: under the CTO", worker("by-cto", r.cto), r.cto},
		{"started by a session in no repo: under it", worker("by-loner", loner), loner},
		{"started by a session of a repo with no lead: under it", worker("by-headless", headless), headless},
	} {
		if got, err := sessionLeadQ(s.db, c.id); err != nil || got != c.parent {
			t.Errorf("%s: sessionLeadQ = %q %v, want %q", c.name, got, err, c.parent)
		}
		a, ok, err := s.Agent(c.id)
		if err != nil || !ok {
			t.Fatalf("%s: %v %v", c.name, ok, err)
		}
		if a.Parent != c.parent {
			t.Errorf("%s: parent = %q, want %q", c.name, a.Parent, c.parent)
		}
	}

	// The member stays the caller: the worker's owner, its place text and the
	// right to give it orders are the member's, and its hand-back notice goes
	// to the member.
	a, _, _ := s.Agent(byMember)
	if a.Worker == nil || a.Worker.Owner != r.member {
		t.Fatalf("worker owner = %+v, want %s", a.Worker, r.member)
	}
	text, err := s.placeText(byMember)
	if err != nil || !strings.Contains(text, "Your caller: "+sessionLabel(s.db, r.member)+".") {
		t.Errorf("place text %q %v", text, err)
	}
	if _, ok, err := orderAbove(s.db, r.member, byMember, s.now()); err != nil || !ok {
		t.Errorf("the caller may not give its worker orders: %v", err)
	}
	m, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: byMember, Recipient: r.member, Type: protocol.TypeNotification, Body: "done", WorkerNotice: true})
	if err != nil || m.To != r.member {
		t.Errorf("worker notice went to %q %v, want %s", m.To, err, r.member)
	}
}
