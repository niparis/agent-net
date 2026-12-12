package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// wasWoken tells whether the gateway claimed a wake of the session. A claim is
// written before the wake frame goes out, so it is the state that proves a wake.
func wasWoken(t *testing.T, s *Store, session string) bool {
	t.Helper()
	var at int64
	if err := s.db.QueryRow(`SELECT wake_attempted_at FROM sessions WHERE id=?`, session).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at != 0
}

// markStopped sends the frame the session's machine sends after an owner or
// CTO stop.
func markStopped(t *testing.T, g *Gateway, node, session string) {
	t.Helper()
	raw, _ := json.Marshal(protocol.SessionRemove{SessionID: session})
	if _, err := g.handle(context.Background(), &nodeConn{id: node}, protocol.FrameSessionStopped, raw); err != nil {
		t.Fatalf("mark stopped: %v", err)
	}
}

// sendTyped sends a message of the given type from the probe's peer session
// and dispatches it. It reports whether dispatch started a wake.
func (p *wakeProbe) sendTyped(t *testing.T, to, typ string) (protocol.Message, bool) {
	t.Helper()
	return p.sendTypedFrom(t, p.from, to, typ)
}

func (p *wakeProbe) sendTypedFrom(t *testing.T, from, to, typ string) (protocol.Message, bool) {
	t.Helper()
	m, _, err := p.s.StoreMessage(protocol.MsgSend{Sender: from, Recipient: to, Type: typ, Body: "hi", IdempotencyKey: "typed-" + typ + "-" + from + "-" + to})
	if err != nil {
		t.Fatal(err)
	}
	return m, p.g.dispatch(context.Background(), m)
}

// A session the owner or the CTO stopped is not woken by a message that needs
// no answer (the old homelab lead woke for six late replies). The sender is
// told why. Once the owner or the CTO starts it again, the mark is over and the
// normal wake returns.
func TestStoppedSessionIsNotWokenByANotificationUntilStartedAgain(t *testing.T) {
	p := newWakeProbe(t)
	id := p.offline(t, "claude", protocol.ModeBackground, protocol.AutonomyWake)
	markStopped(t, p.g, p.node, id)

	m, started := p.sendTyped(t, id, protocol.TypeNotification)
	if started || wasWoken(t, p.s, id) {
		t.Fatal("a notification woke a session the owner stopped")
	}
	if reason := p.g.waitingReason(mustAgent(t, p.s, id), m); !strings.Contains(reason, "the owner or the CTO stopped it") {
		t.Fatalf("waiting reason = %q, want that the owner or the CTO stopped it", reason)
	}

	// The owner resumes it, and later it goes offline again.
	if _, err := p.s.UpsertSession(p.node, protocol.SessionInfo{Harness: "claude", NativeID: "claude-native", Cwd: "/w/proj", Mode: protocol.ModeBackground, Status: "idle"}); err != nil {
		t.Fatal(err)
	}
	if err := p.s.SetSessionOffline(p.node, id); err != nil {
		t.Fatal(err)
	}
	p.message(t, id)
	p.expectWake(t, id)
}

// ownerOrCTOSender registers a sender of the given kind on the probe's node
// and returns its session ID.
func ownerOrCTOSender(t *testing.T, p *wakeProbe, who string) string {
	t.Helper()
	switch who {
	case "owner":
		id, err := p.s.UpsertSession(p.node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID})
		if err != nil {
			t.Fatal(err)
		}
		return id
	case "cto":
		id, err := p.s.RegisterCTOSession(p.node)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	t.Fatalf("unknown sender %q", who)
	return ""
}

// A request from the owner or the CTO to a stopped session wakes it, the way a
// resume does. The message stays addressed to that session: it is not moved to
// the lead. This is the owner's ping from the TUI.
func TestOwnerOrCTORequestToAStoppedSessionWakesIt(t *testing.T) {
	for _, who := range []string{"owner", "cto"} {
		for _, harness := range []string{"opencode", "claude"} {
			t.Run(who+"/"+harness, func(t *testing.T) {
				p := newWakeProbe(t)
				id := p.offline(t, harness, protocol.ModeBackground, protocol.AutonomyOff)
				from := ownerOrCTOSender(t, p, who)
				markStopped(t, p.g, p.node, id)

				m, started := p.sendTypedFrom(t, from, id, protocol.TypeRequest)
				if !started {
					t.Fatalf("a request from the %s did not wake the stopped session", who)
				}
				p.expectWake(t, id)
				if got, _, _ := p.s.Message(m.ID); got.To != id {
					t.Fatalf("the request moved to %s, want it kept for %s", got.To, id)
				}
			})
		}
	}
}

// A stop is lifted only on the session that gets the request. Lead routing
// moves a peer's request off a stopped member, which leaves it stopped. It
// never moves one from the owner or the CTO.
func TestOnlyTheSessionThatGetsTheRequestHasItsStopLifted(t *testing.T) {
	for _, who := range []string{"peer", "owner", "cto"} {
		t.Run(who, func(t *testing.T) {
			r := newLeadRig(t)
			from := r.outsider
			switch who {
			case "owner":
				id, err := r.s.UpsertSession(r.node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID})
				if err != nil {
					t.Fatal(err)
				}
				from = id
			case "cto":
				id, err := r.s.RegisterCTOSession(r.node)
				if err != nil {
					t.Fatal(err)
				}
				from = id
			}
			if err := r.s.MarkSessionStopped(r.node, r.member1); err != nil {
				t.Fatal(err)
			}
			m, _, _, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: from, Recipient: r.member1, Type: protocol.TypeRequest, Body: "hi"})
			if err != nil {
				t.Fatal(err)
			}
			want, stopped := r.member1, false
			if who == "peer" {
				want, stopped = r.lead, true
			}
			if m.To != want {
				t.Fatalf("the request went to %s, want %s", m.To, want)
			}
			if got := r.s.WakeBlocked(r.member1); got != stopped {
				t.Fatalf("member stopped = %v, want %v", got, stopped)
			}
		})
	}
}

// An overrule sends the request again in the owner's name, so it lifts a stop.
// Letting the decision stand only sends a notice, and a peer cannot resolve an
// outcome, so neither brings the session back.
func TestOnlyAnOwnersOverruleLiftsAStop(t *testing.T) {
	for action, stopped := range map[string]bool{"let_stand": true, "overrule": false} {
		t.Run(action, func(t *testing.T) {
			p := newWakeProbe(t)
			id := p.offline(t, "opencode", protocol.ModeBackground, protocol.AutonomyOff)
			owner := ownerOrCTOSender(t, p, "owner")
			req, _ := p.sendTyped(t, id, protocol.TypeRequest)
			rep, _, err := p.s.StoreMessage(protocol.MsgSend{Sender: id, Recipient: p.from, ParentID: req.ID, Body: "no", ReplyOutcome: protocol.ReplyOutcome{Outcome: "reject", Reason: "no"}})
			if err != nil {
				t.Fatal(err)
			}
			markStopped(t, p.g, p.node, id)

			if _, err := p.s.ResolveOutcome(rep.ID, p.from, action); err == nil || !p.s.WakeBlocked(id) {
				t.Fatalf("a peer resolved the outcome (err %v), or lifted the stop", err)
			}
			if _, err := p.s.ResolveOutcome(rep.ID, owner, action); err != nil {
				t.Fatal(err)
			}
			if got := p.s.WakeBlocked(id); got != stopped {
				t.Fatalf("session stopped = %v, want %v", got, stopped)
			}
		})
	}
}

// Mail from the owner or the CTO that was queued before a stop is not a reason
// to start the stopped session when its machine reconnects. Only a request
// sent after the stop lifts it, and that is decided at send time.
func TestOwnerOrCTOMailQueuedBeforeAStopDoesNotWakeOnReconnect(t *testing.T) {
	for _, who := range []string{"owner", "cto"} {
		t.Run(who, func(t *testing.T) {
			p := newWakeProbe(t)
			id := p.offline(t, "opencode", protocol.ModeBackground, protocol.AutonomyOff)
			from := ownerOrCTOSender(t, p, who)
			m, _, err := p.s.StoreMessage(protocol.MsgSend{Sender: from, Recipient: id, Type: protocol.TypeRequest, Body: "hi", IdempotencyKey: "queued-" + who})
			if err != nil {
				t.Fatal(err)
			}
			markStopped(t, p.g, p.node, id)
			if wasWoken(t, p.s, id) {
				t.Fatalf("stopping the session woke it for the queued request %s", m.ID)
			}
			p.g.wakePending(context.Background(), p.node)
			if wasWoken(t, p.s, id) {
				t.Fatal("reconnecting woke the stopped session for mail queued before the stop")
			}
			if got, _, _ := p.s.Message(m.ID); got.State != protocol.StateStored {
				t.Fatalf("message state = %s, want it still queued", got.State)
			}
		})
	}
}

// A peer's request does not bring back a session the owner or the CTO
// stopped: the stopped sessions keep coming back otherwise. It takes the path of
// any message to a stopped session: it moves on, or waits.
func TestPeerRequestToAStoppedSessionDoesNotWakeIt(t *testing.T) {
	p := newWakeProbe(t)
	id := p.offline(t, "opencode", protocol.ModeBackground, protocol.AutonomyOff)
	markStopped(t, p.g, p.node, id)

	if _, started := p.sendTyped(t, id, protocol.TypeRequest); started || wasWoken(t, p.s, id) {
		t.Fatal("a peer's request woke a session the owner stopped")
	}
	p.expectNoWake(t)
}

// A message that waited when the owner stopped the session moves on and does
// not wake it: the owner stopped it knowing the message was there.
func TestRequestThatWaitedAtTheStopDoesNotWakeTheSession(t *testing.T) {
	p := newWakeProbe(t)
	id := p.offline(t, "opencode", protocol.ModeBackground, protocol.AutonomyOff)
	m, _, err := p.s.StoreMessage(protocol.MsgSend{Sender: p.from, Recipient: id, Type: protocol.TypeRequest, Body: "hi", IdempotencyKey: "waits"})
	if err != nil {
		t.Fatal(err)
	}
	markStopped(t, p.g, p.node, id)
	if wasWoken(t, p.s, id) {
		t.Fatalf("stopping the session woke it for the waiting message %s", m.ID)
	}
}

// A request does not wake a session whose role moved or an archived one: only
// the owner's stop is lifted by a message sent on purpose.
func TestRequestToAnArchivedStoppedSessionDoesNotWakeIt(t *testing.T) {
	p := newWakeProbe(t)
	id := p.offline(t, "opencode", protocol.ModeBackground, protocol.AutonomyOff)
	markStopped(t, p.g, p.node, id)
	if _, err := p.s.ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{id}}); err != nil {
		t.Fatal(err)
	}
	if _, started := p.sendTyped(t, id, protocol.TypeRequest); started || wasWoken(t, p.s, id) {
		t.Fatal("a request woke an archived session")
	}
}

// Only the machine that holds a session may mark it stopped.
func TestOnlyTheSessionsMachineMarksItStopped(t *testing.T) {
	p := newWakeProbe(t)
	id := p.offline(t, "claude", protocol.ModeBackground, protocol.AutonomyWake)
	raw, _ := json.Marshal(protocol.SessionRemove{SessionID: id})
	other := mustAgent(t, p.s, p.from).NodeID
	if _, err := p.g.handle(context.Background(), &nodeConn{id: other}, protocol.FrameSessionStopped, raw); err == nil {
		t.Fatal("another machine marked the session stopped")
	}
}

// An archived session is never woken, by a message or by a ready step.
func TestArchivedSessionIsNeverWoken(t *testing.T) {
	p := newWakeProbe(t)
	id := p.offline(t, "claude", protocol.ModeBackground, protocol.AutonomyWake)
	// An archived session is hidden from the views, so keep the one from before.
	view := mustAgent(t, p.s, id)
	if _, err := p.s.ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{id}}); err != nil {
		t.Fatal(err)
	}
	if _, started := p.sendMessage(t, id); started {
		t.Fatal("a message woke an archived session")
	}
	if p.g.wakeSessionAs(context.Background(), view, false, false) {
		t.Fatal("a step wake woke an archived session")
	}
	if wasWoken(t, p.s, id) {
		t.Fatal("the gateway claimed a wake of an archived session")
	}
}

// When merger.set moves the merger role, the old merger is stood down for the
// new one (the old Fable merger woke for a reply five minutes after the move).
// A late message to it goes to the new merger, with a note that names the
// session it was sent to.
func TestMessageToAMovedMergerGoesToTheNewMerger(t *testing.T) {
	r := newReplaceRedirectRig(t)
	old, fresh := r.sonnet, r.caller
	for _, id := range []string{old, fresh} {
		if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a, SessionID: id}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.s.SetSessionOffline(r.a, old); err != nil {
		t.Fatal(err)
	}
	m, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.deepseek, Recipient: old, Body: "late reply"})
	if err != nil {
		t.Fatal(err)
	}
	r.g.dispatch(context.Background(), m)
	got := r.waitDelivered(m.ID)
	if got.To != fresh {
		t.Fatalf("delivered to %s, want the new merger %s", got.To, fresh)
	}
	if len(got.CitedNotes) == 0 || !strings.Contains(got.CitedNotes[0], old) || !strings.Contains(got.CitedNotes[0], "merger role moved") {
		t.Fatalf("notes = %q, want a note that names %s and says the merger role moved", got.CitedNotes, old)
	}
	if wasWoken(t, r.s, old) {
		t.Fatal("the old merger was woken")
	}
	receipt, err := r.s.redirectReceipt(m)
	if err != nil || !strings.Contains(receipt, fresh) {
		t.Fatalf("sender receipt = %q (%v), want it to name %s", receipt, err, fresh)
	}
}

// When the merger role ends with no new merger, a late message to the old
// merger goes to the project lead, with the note.
func TestMessageToAnEndedMergerGoesToTheProjectLead(t *testing.T) {
	r := newReplaceRedirectRig(t)
	r.s.graphRefsOn.Store(true)
	old, lead := r.sonnet, r.caller
	if err := r.s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &protocol.GraphRef{Kind: "session", ID: lead}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a, SessionID: old}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(r.a, old); err != nil {
		t.Fatal(err)
	}
	m, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.deepseek, Recipient: old, Body: "late reply"})
	if err != nil {
		t.Fatal(err)
	}
	r.g.dispatch(context.Background(), m)
	got := r.waitDelivered(m.ID)
	if got.To != lead {
		t.Fatalf("delivered to %s, want the project lead %s", got.To, lead)
	}
	if len(got.CitedNotes) == 0 || !strings.Contains(got.CitedNotes[0], old) || !strings.Contains(got.CitedNotes[0], "the lead of its project") {
		t.Fatalf("notes = %q, want a note that names %s and says it came as project lead", got.CitedNotes, old)
	}
	if wasWoken(t, r.s, old) {
		t.Fatal("the old merger was woken")
	}
}

// When the lead role moves to another session, the old lead session is stood
// down for the new one, and its late messages go there.
func TestMessageToAMovedLeadGoesToTheNewLead(t *testing.T) {
	r := newReplaceRedirectRig(t)
	r.s.graphRefsOn.Store(true)
	old, fresh := r.caller, r.sonnet
	for _, id := range []string{old, fresh} {
		if err := r.s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &protocol.GraphRef{Kind: "session", ID: id}}, "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.s.SetSessionOffline(r.a, old); err != nil {
		t.Fatal(err)
	}
	m, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: r.deepseek, Recipient: old, Body: "late reply"})
	if err != nil {
		t.Fatal(err)
	}
	r.g.dispatch(context.Background(), m)
	got := r.waitDelivered(m.ID)
	if got.To != fresh {
		t.Fatalf("delivered to %s, want the new lead %s", got.To, fresh)
	}
	if len(got.CitedNotes) == 0 || !strings.Contains(got.CitedNotes[0], old) || !strings.Contains(got.CitedNotes[0], "lead role moved") {
		t.Fatalf("notes = %q, want a note that names %s and says the lead role moved", got.CitedNotes, old)
	}
	if wasWoken(t, r.s, old) {
		t.Fatal("the old lead was woken")
	}
}

func mustAgent(t *testing.T, s *Store, id string) protocol.AgentView {
	t.Helper()
	a, ok, err := s.Agent(id)
	if err != nil || !ok {
		t.Fatalf("session %s: ok=%v err=%v", id, ok, err)
	}
	return a
}

// A message is never handed back to its sender: the project lead's own reply
// to an ended merger waits under the merger, and the merger is not woken.
func TestLeadsReplyToAnEndedMergerIsNotHandedBack(t *testing.T) {
	r := newReplaceRedirectRig(t)
	r.s.graphRefsOn.Store(true)
	old, lead := r.sonnet, r.caller
	if err := r.s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &protocol.GraphRef{Kind: "session", ID: lead}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a, SessionID: old}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(r.a, old); err != nil {
		t.Fatal(err)
	}
	m, _, err := r.s.StoreMessage(protocol.MsgSend{Sender: lead, Recipient: old, Body: "thanks"})
	if err != nil {
		t.Fatal(err)
	}
	if r.g.dispatch(context.Background(), m) || wasWoken(t, r.s, old) {
		t.Fatal("the ended merger was woken")
	}
	stored, ok, err := r.s.Message(m.ID)
	if err != nil || !ok || stored.To != old {
		t.Fatalf("the reply is stored for %q, want it to wait for %s (%v)", stored.To, old, err)
	}
}
