package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// leadRig is one Repo with a pinned lead session, two member sessions of the
// same Agent, and a sender outside the Repo. It matches the homelab routing
// fault: members share the lead Agent, and the pinned lead session is the one
// that must get a redirected request.
type leadRig struct {
	s                          *Store
	clk                        *clock
	node, lead, agent          string
	member1, member2, outsider string
}

func newLeadRig(t *testing.T) *leadRig {
	t.Helper()
	s, clk := newTestStore(t)
	s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`)
	if err := s.loadGraphRefs(); err != nil {
		t.Fatal(err)
	}
	ids, node := graphSessions(t, s, "demo", "other")
	lead := ids["demo"]
	var agent string
	if err := s.db.QueryRow(`SELECT agent_id FROM sessions WHERE id=?`, lead).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	r := &leadRig{s: s, clk: clk, node: node, lead: lead, agent: agent, outsider: ids["other"]}
	for i, name := range []string{"homelab-agent 2", "homelab-agent 3"} {
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "member-" + name,
			Cwd: "/w/demo/" + name, Name: name, Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE sessions SET agent_id=?,last_seen=? WHERE id=?`, agent, clk.now().Add(time.Duration(2-i)*time.Second).UnixNano(), id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			r.member1 = id
		} else {
			r.member2 = id
		}
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id=?`, lead, agent); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *leadRig) splitLeadSession(t *testing.T) {
	t.Helper()
	if err := r.s.AddArchitect("homelab-lead", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id='homelab-lead' WHERE id=?`, r.lead); err != nil {
		t.Fatal(err)
	}
}

func (r *leadRig) setWaiting(t *testing.T, id string, waiting bool) {
	t.Helper()
	value := ""
	if waiting {
		raw, _ := json.Marshal(protocol.Waiting{Kind: protocol.WaitingInput, Text: "deploy approval", Since: r.clk.now().Unix()})
		value = string(raw)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET online=1,waiting=? WHERE id=?`, value, id); err != nil {
		t.Fatal(err)
	}
}

// A message from one member's Agent to another member of the same Agent must
// not bounce between members: it goes to the pinned lead session.
func TestLeadRouteMemberToMemberUsesPinnedLeadSession(t *testing.T) {
	t.Parallel()
	r := newLeadRig(t)
	// The live homelab split: the pinned lead session belongs to its own Agent
	// node while the members still belong to the lead Agent.
	r.splitLeadSession(t)
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outsider, Recipient: r.member1, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.lead {
		t.Fatalf("message went to %s, want the pinned lead %s (members %s, %s)", m.To, r.lead, r.member1, r.member2)
	}
	if !strings.Contains(note, "Redirected") || !strings.Contains(m.Body, "You lead ") {
		t.Fatalf("redirect note %q or lead line missing: %q", note, m.Body)
	}
	if m.To == r.member2 {
		t.Fatal("message bounced to the other member")
	}
}

// A message addressed to the pinned lead session stays with it even when the
// session now belongs to another Agent node. The Agent that pins it must not
// redirect the message away to one of its own members.
func TestLeadRouteKeepsMessageToPinnedLeadSessionOfAnotherAgent(t *testing.T) {
	t.Parallel()
	r := newLeadRig(t)
	r.splitLeadSession(t)
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outsider, Recipient: r.lead, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.lead || note != "" {
		t.Fatalf("message went to %s with note %q, want it to stay with %s", m.To, note, r.lead)
	}
}

// An offline pinned lead session still gets the request, queued for its wake.
// Another live member of the same Agent must not take it.
func TestLeadRouteOfflinePinnedLeadGetsTheMessage(t *testing.T) {
	t.Parallel()
	r := newLeadRig(t)
	if err := r.s.SetSessionOffline(r.node, r.lead); err != nil {
		t.Fatal(err)
	}
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outsider, Recipient: r.member1, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.lead {
		t.Fatalf("message went to %s, want the offline pinned lead %s (note %q)", m.To, r.lead, note)
	}
	if m.State != protocol.StateStored {
		t.Fatalf("state %s, want stored for the wake", m.State)
	}
}

// A lead session that waits for its user cannot take the request. Another
// live session of the lead Agent gets it, and it is not addressed as the lead.
func TestLeadRouteSkipsWaitingLeadSession(t *testing.T) {
	t.Parallel()
	r := newLeadRig(t)
	r.setWaiting(t, r.lead, true)
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outsider, Recipient: r.member2, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.member1 {
		t.Fatalf("message went to %s, want the other live session %s (note %q)", m.To, r.member1, note)
	}
	if strings.Contains(m.Body, "You lead ") {
		t.Fatalf("a fallback session was told it leads: %q", m.Body)
	}
	if !strings.Contains(m.Body, "waiting for its user") {
		t.Fatalf("fallback body does not say why: %q", m.Body)
	}
}

// With no other live session, a waiting lead means the message is delivered as
// addressed and the sender's note says why.
func TestLeadRouteWaitingLeadFallsBackToAddressedWithNote(t *testing.T) {
	t.Parallel()
	r := newLeadRig(t)
	r.setWaiting(t, r.lead, true)
	for _, id := range []string{r.member1, r.member2} {
		if err := r.s.SetSessionOffline(r.node, id); err != nil {
			t.Fatal(err)
		}
	}
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outsider, Recipient: r.member2, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.member2 {
		t.Fatalf("message went to %s, want the addressed session %s", m.To, r.member2)
	}
	if strings.Contains(note, "Redirected") || !strings.Contains(note, "waiting for its user") {
		t.Fatalf("note %q does not say the lead waits", note)
	}
}
