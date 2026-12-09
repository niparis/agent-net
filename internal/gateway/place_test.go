package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// placeRig is the Repo "demo" led by the Agent "other" (decision 0205). The
// lead session is the one of "other"; the member session is the one of
// "demo", which works in the Repo; "outside" leads its own Repo. The CTO is
// registered, so a lead sits under it.
type placeRig struct {
	s                          *Store
	lead, member, outside, cto string
}

func newPlaceRig(t *testing.T) placeRig {
	t.Helper()
	s := teamStore(t)
	r := placeRig{s: s}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&r.lead); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&r.member); err != nil {
		t.Fatal(err)
	}
	ids, node := graphSessions(t, s, "outside")
	r.outside = ids["outside"]
	if _, err := s.db.Exec(`UPDATE sessions SET name='forge-lead' WHERE id=?`, r.lead); err != nil {
		t.Fatal(err)
	}
	// A Team is a label: it places nobody.
	agent := protocol.GraphRef{Kind: "agent", ID: "other"}
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Purpose: "Build the forge.", Owner: &agent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id='other' WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	cto, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	r.cto = cto
	return r
}

// A Repo's lead is told what it leads, that the CTO is its lead, and where
// owner questions go.
func TestPlaceTextLead(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	got, err := r.s.placeText(r.lead)
	if err != nil {
		t.Fatal(err)
	}
	want := "[agent-net] You lead repo demo. Members: demo. You lead repo other. " +
		"Your lead: the CTO. Owner questions go to the chief of staff."
	if got != want {
		t.Fatalf("lead place:\n%s\nwant:\n%s", got, want)
	}
}

// A member is told its lead and that owner questions go to it. The merge line
// is the charter's steps line.
func TestPlaceTextMember(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	got, err := r.s.placeText(r.member)
	if err != nil {
		t.Fatal(err)
	}
	want := "[agent-net] Your lead: forge-lead. Owner questions go to forge-lead."
	if got != want {
		t.Fatalf("member place:\n%s\nwant:\n%s", got, want)
	}
}

// A Team changes nothing: archiving it leaves every place as it was.
func TestPlaceTextIgnoresTeams(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	before := map[string]string{}
	for _, id := range []string{r.lead, r.member, r.outside} {
		got, err := r.s.placeText(id)
		if err != nil || got == "" {
			t.Fatalf("place of %s: %q %v", id, got, err)
		}
		before[id] = got
	}
	if _, err := r.s.db.Exec(`UPDATE teams SET active=0 WHERE id='alpha'`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{r.lead, r.member, r.outside} {
		if got, err := r.s.placeText(id); err != nil || got != before[id] {
			t.Fatalf("archived team moved %s: %q %v", id, got, err)
		}
	}
}

// Only the pinned lead session leads: another session of the lead Agent sits
// under it and is told so.
func TestPlaceTextFollowsTheLeadPin(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	var node string
	if err := r.s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	second, err := r.s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "second", Repo: protocol.RepoInfo{Project: "other"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.s.db.Exec(`UPDATE sessions SET agent_id='other' WHERE id=?`, second); err != nil {
		t.Fatal(err)
	}
	if _, err = r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, second); err != nil {
		t.Fatal(err)
	}
	if got, err := r.s.placeText(r.lead); err != nil || strings.Contains(got, "You lead") || !strings.Contains(got, "Your lead: ") {
		t.Fatalf("unpinned session still leads: %q %v", got, err)
	}
	if got, err := r.s.placeText(second); err != nil || !strings.Contains(got, "You lead repo demo.") {
		t.Fatalf("pinned session: %q %v", got, err)
	}
}

// A worker is told only who its caller is.
func TestPlaceTextWorkerNamesItsCaller(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`UPDATE sessions SET worker=json_object('owner',?) WHERE id=?`, r.lead, r.outside); err != nil {
		t.Fatal(err)
	}
	got, err := r.s.placeText(r.outside)
	want := "[agent-net] Your caller: forge-lead. Report to it, not to the owner."
	if err != nil || got != want {
		t.Fatalf("worker place: %q %v", got, err)
	}
}

// A worker's turns carry only its caller line: its brief holds the charter.
func TestContextTextOfAWorkerIsItsCallerOnly(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`UPDATE sessions SET worker=json_object('owner',?) WHERE id=?`, r.lead, r.member); err != nil {
		t.Fatal(err)
	}
	got, err := r.s.contextText(r.member)
	if err != nil || got != "[agent-net] Your caller: forge-lead. Report to it, not to the owner." {
		t.Fatalf("worker context: %q %v", got, err)
	}
}

// context.get carries the place line first, then the node charter.
func TestContextGetCarriesPlace(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	got, err := r.s.contextText(r.lead)
	if err != nil || !strings.Contains(got, "You lead repo demo.") {
		t.Fatalf("context: %q %v", got, err)
	}
	if got, err = r.s.contextText(r.member); err != nil || !strings.Contains(got, "Your lead: forge-lead.") {
		t.Fatalf("member context: %q %v", got, err)
	}
}

func TestRedirectNoteSaysWhatToDo(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`UPDATE sessions SET name='ingest-forge' WHERE id=?`, r.member); err != nil {
		t.Fatal(err)
	}
	m, _, route, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil {
		t.Fatal(err)
	}
	wantNote := "Redirected to other (lead of demo); originally sent to ingest-forge."
	if route != wantNote {
		t.Fatalf("receipt note %q", route)
	}
	wantBody := wantNote + "\nYou lead demo: answer this or hand it off to ingest-forge with agent_message_handoff.\nplease ingest"
	if m.To != r.lead || m.Body != wantBody {
		t.Fatalf("body:\n%q\nwant:\n%q (to %s)", m.Body, wantBody, m.To)
	}
	// An idempotent retry still returns the one-line receipt note.
	q := protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "again", IdempotencyKey: "k1"}
	if _, _, _, err = r.s.StoreLeadMessage(q); err != nil {
		t.Fatal(err)
	}
	_, created, again, err := r.s.StoreLeadMessage(q)
	if err != nil || created || again != wantNote {
		t.Fatalf("retry note %q created=%v %v", again, created, err)
	}
}

// The lead passes a request to a member. The member sees the original sender,
// answers the asker directly, and the lead gets a copy of the answer.
func TestHandoffKeepsSenderAndCopiesReplyToLead(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	routed, _, _, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil || routed.To != r.lead {
		t.Fatalf("routed: %+v %v", routed, err)
	}
	h, err := r.s.StoreHandoff(protocol.MsgHandoff{Sender: r.lead, MessageID: routed.ID, Recipient: r.member, Note: "this is yours"})
	if err != nil {
		t.Fatal(err)
	}
	if h.From != r.outside || h.To != r.member || h.Type != protocol.TypeRequest || h.ConversationID != routed.ConversationID {
		t.Fatalf("handoff keeps sender: %+v", h)
	}
	for _, want := range []string{"Handed off to you by forge-lead", "this is yours", "please ingest"} {
		if !strings.Contains(h.Body, want) {
			t.Fatalf("handoff body lacks %q:\n%s", want, h.Body)
		}
	}
	if strings.Contains(h.Body, "Redirected to") || strings.Contains(h.Body, "You lead demo") {
		t.Fatalf("handoff body keeps the lead's routing note:\n%s", h.Body)
	}
	if got, _, _ := r.s.Message(routed.ID); got.State != protocol.StateReplied {
		t.Fatalf("the lead's copy of the request stays open: %s", got.State)
	}

	reply, _, route, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.member, Recipient: r.outside, ParentID: h.ID, Body: "done, ingested"})
	if err != nil || reply.To != r.outside || reply.From != r.member || route != "" {
		t.Fatalf("reply goes to the asker: %+v %q %v", reply, route, err)
	}
	var copyTo, copyBody, copyType, copyFrom string
	err = r.s.db.QueryRow(`SELECT recipient,body,type,sender FROM messages WHERE conversation_id=? AND recipient=? AND id<>?`, h.ConversationID, r.lead, routed.ID).Scan(&copyTo, &copyBody, &copyType, &copyFrom)
	if err != nil {
		t.Fatalf("no copy for the lead: %v", err)
	}
	if copyType != protocol.TypeNotification || copyFrom != r.member || !strings.Contains(copyBody, "done, ingested") {
		t.Fatalf("copy: %s %s %q", copyType, copyFrom, copyBody)
	}
	// Pending delivery includes the copy: it is an ordinary stored message.
	var stored int
	if err = r.s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE recipient=? AND state='stored' AND type='notification'`, r.lead).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("stored copies %d %v", stored, err)
	}
}

// A reply to an ordinary request, one nobody handed off, makes no copy.
func TestReplyWithoutHandoffMakesNoCopy(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	req, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.member, Recipient: r.outside, Body: "question"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = r.s.StoreMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, ParentID: req.ID, Body: "answer"}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = r.s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE type='notification'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("copies %d %v", n, err)
	}
}

// Only the recipient of a message can hand it off, and only to a real session.
func TestHandoffNeedsTheMessageToBeYours(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	routed, _, _, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]protocol.MsgHandoff{
		"not the recipient": {Sender: r.member, MessageID: routed.ID, Recipient: r.lead},
		"unknown message":   {Sender: r.lead, MessageID: "m_nope", Recipient: r.member},
		"unknown session":   {Sender: r.lead, MessageID: routed.ID, Recipient: "s_nope"},
		"to the asker":      {Sender: r.lead, MessageID: routed.ID, Recipient: r.outside},
		"to yourself":       {Sender: r.lead, MessageID: routed.ID, Recipient: r.lead},
	} {
		if _, err := r.s.StoreHandoff(p); err == nil {
			t.Errorf("%s: handoff accepted", name)
		}
	}
	// A reply cannot be handed off: it already has an asker's thread to answer.
	req, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.lead, Recipient: r.outside, Body: "q"})
	if err != nil {
		t.Fatal(err)
	}
	rep, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.lead, ParentID: req.ID, Body: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.s.StoreHandoff(protocol.MsgHandoff{Sender: r.lead, MessageID: rep.ID, Recipient: r.member}); err == nil {
		t.Error("reply handed off")
	}
}

// A retry with the same key returns the first hand-off.
func TestHandoffIsIdempotent(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	routed, _, _, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil {
		t.Fatal(err)
	}
	p := protocol.MsgHandoff{Sender: r.lead, MessageID: routed.ID, Recipient: r.member, IdempotencyKey: "same"}
	first, err := r.s.StoreHandoff(p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.s.StoreHandoff(p)
	if err != nil || second.ID != first.ID {
		t.Fatalf("retry: %+v %v", second, err)
	}
}

// The request rule from the asker to the member still applies to a hand-off.
func TestHandoffKeepsRequestRules(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	routed, _, _, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.s.SetEdge(protocol.Edge{From: "outside", To: "demo", Kind: "depends", Rule: "ask"}, "owner"); err != nil {
		t.Fatal(err)
	}
	held, err := r.s.StoreHandoff(protocol.MsgHandoff{Sender: r.lead, MessageID: routed.ID, Recipient: r.member, IdempotencyKey: "a"})
	if err != nil || held.State != protocol.StateHeld {
		t.Fatalf("ask rule: %+v %v", held, err)
	}
	if err = r.s.SetEdge(protocol.Edge{From: "outside", To: "demo", Kind: "depends", Rule: "never"}, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err = r.s.StoreHandoff(protocol.MsgHandoff{Sender: r.lead, MessageID: routed.ID, Recipient: r.member, IdempotencyKey: "b"}); err == nil {
		t.Fatal("hand-off passed a never rule")
	}
}

// A reply threaded by conversation, without a parent ID, also reaches the asker
// and the lead.
func TestHandoffReplyThreadedByConversation(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	routed, _, _, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := r.s.StoreHandoff(protocol.MsgHandoff{Sender: r.lead, MessageID: routed.ID, Recipient: r.member})
	if err != nil {
		t.Fatal(err)
	}
	reply, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.member, Recipient: r.outside, ConversationID: h.ConversationID, Body: "done"})
	if err != nil || reply.To != r.outside {
		t.Fatalf("threaded reply: %+v %v", reply, err)
	}
	cp, ok, err := r.s.HandoffCopy(reply.ID)
	if err != nil || !ok || cp.To != r.lead || !strings.Contains(cp.Body, "done") {
		t.Fatalf("lead copy: %+v %v %v", cp, ok, err)
	}
}

// The redirect note says how long the lead it sends to has been busy.
func TestRedirectNoteNamesBusyLead(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`UPDATE sessions SET name='ingest-forge' WHERE id=?`, r.member); err != nil {
		t.Fatal(err)
	}
	since := r.s.now().Add(-23 * time.Minute).UnixNano()
	if _, err := r.s.db.Exec(`UPDATE sessions SET status='busy', busy_since=? WHERE id=?`, since, r.lead); err != nil {
		t.Fatal(err)
	}
	m, _, route, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest"})
	if err != nil {
		t.Fatal(err)
	}
	want := "Redirected to other (lead of demo, busy 23m); originally sent to ingest-forge."
	if route != want || m.To != r.lead {
		t.Fatalf("note %q to %s, want %q to %s", route, m.To, want, r.lead)
	}
}
