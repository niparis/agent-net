package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestLeadRouteOutsideAndCrew(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var lead, outsider, node string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&lead, &node); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	target, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper',name='Helper' WHERE id=?`, target); err != nil {
		t.Fatal(err)
	}
	send := func(from string) (protocol.Message, string) {
		t.Helper()
		m, _, route, e := s.StoreLeadMessage(protocol.MsgSend{Sender: from, Recipient: target, Body: "hello"})
		if e != nil {
			t.Fatal(e)
		}
		return m, route
	}
	m, route := send(outsider)
	if m.To != lead || !strings.Contains(m.Body, "originally sent to Helper") || !strings.Contains(route, "Redirected") {
		t.Fatalf("redirect: %+v %q", m, route)
	}
	m, route = send(lead)
	if m.To != target || strings.Contains(route, "Redirected") {
		t.Fatalf("crew redirected: %+v %q", m, route)
	}
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "owner", NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	m, _ = send(owner)
	if m.To != target {
		t.Fatal("owner redirected")
	}
	cto, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "cto"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES('cto_session',?,0) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, cto); err != nil {
		t.Fatal(err)
	}
	m, _ = send(cto)
	if m.To != target {
		t.Fatal("CTO redirected")
	}
	if _, err = s.db.Exec(`UPDATE sessions SET online=0 WHERE id=?`, lead); err != nil {
		t.Fatal(err)
	}
	// A lead Agent has no lead session without a pin, so the request stays
	// where it was addressed and the sender is told why.
	if _, err = s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	m, route = send(outsider)
	if m.To != target || !strings.Contains(route, "no lead session") {
		t.Fatalf("dead lead: %+v %q", m, route)
	}
}

func TestTeamLeadRoute(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var lead, target, outsider string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&lead); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider = ids["outside"]
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	team := protocol.GraphRef{Kind: "team", ID: "alpha"}
	agent := protocol.GraphRef{Kind: "agent", ID: "other"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &agent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	if err := s.SetLead(protocol.LeadSetRequest{Ref: repo}, "owner", false); err != nil {
		t.Fatal(err)
	}
	m, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, Body: "hello"})
	if err != nil || m.To != lead || !strings.Contains(m.Body, "lead of Alpha") {
		t.Fatalf("team route: %+v %v", m, err)
	}
	_ = team
}

func TestLeadRouteWorkerCallerAndNoLead(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var caller, node, outsider string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&caller, &node); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id='helper' WHERE id=?`, caller); err != nil {
		t.Fatal(err)
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "worker", Repo: protocol.RepoInfo{Project: "other"}, Worker: &protocol.WorkerInfo{ID: "w", Owner: caller}})
	if err != nil {
		t.Fatal(err)
	}
	m, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: worker, Recipient: caller, Body: "finished"})
	if err != nil || m.To != caller {
		t.Fatalf("worker caller: %+v %v", m, err)
	}
	if err = s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: caller, Body: "hello"})
	if err != nil || m.To != caller || !strings.Contains(note, "No lead") {
		t.Fatalf("no lead: %+v %q %v", m, note, err)
	}
}

func TestLeadRouteIdempotentReceipt(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var lead, node, outsider string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&lead, &node); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	target, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper' WHERE id=?`, target); err != nil {
		t.Fatal(err)
	}
	q := protocol.MsgSend{Sender: outsider, Recipient: target, Body: "hello", IdempotencyKey: "same"}
	first, _, note, err := s.StoreLeadMessage(q)
	if err != nil || first.To != lead || note == "" {
		t.Fatalf("first: %+v %q %v", first, note, err)
	}
	second, created, again, err := s.StoreLeadMessage(q)
	if err != nil || created || first.ID != second.ID || note != again {
		t.Fatalf("retry: %+v %q %v", second, again, err)
	}
}

// A reply must reach the session that sent the message it answers, even when
// the sender is outside the recipient's team. Only new requests and
// notifications still go to the lead.
func TestTeamLeadRouteReplyReachesParentSender(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var target, lead string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&lead); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider := ids["outside"]
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	agent := protocol.GraphRef{Kind: "agent", ID: "other"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &agent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	if err := s.SetLead(protocol.LeadSetRequest{Ref: repo}, "owner", false); err != nil {
		t.Fatal(err)
	}

	req, _, err := s.StoreMessage(protocol.MsgSend{Sender: target, Recipient: outsider, Body: "question"})
	if err != nil {
		t.Fatal(err)
	}
	reply, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, ParentID: req.ID, Body: "answer"})
	if err != nil || reply.To != target || note != "" {
		t.Fatalf("reply went to %s instead of %s (note %q): %v", reply.To, target, note, err)
	}

	// A new request from the same outside session still goes to the lead.
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, Body: "new request"})
	if err != nil || m.To != lead || !strings.Contains(note, "Redirected") {
		t.Fatalf("new request: %+v %q %v", m, note, err)
	}
}

// A message sent into a conversation started by a team member must reach that
// member even without a parent_id, rather than redirecting to the team lead.
func TestTeamLeadRouteConversationMemberReachesMember(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var target, lead string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&lead); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider := ids["outside"]
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	agent := protocol.GraphRef{Kind: "agent", ID: "other"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &agent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	teamWrite(t, s, protocol.TeamWrite{Action: "asks_to", ID: "alpha", AsksTo: protocol.AsksToLead})
	if err := s.SetLead(protocol.LeadSetRequest{Ref: repo}, "owner", false); err != nil {
		t.Fatal(err)
	}

	req, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: target, Recipient: outsider, Body: "question"})
	if err != nil {
		t.Fatal(err)
	}
	ans, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, ConversationID: req.ConversationID, Body: "answer in conversation"})
	if err != nil || ans.To != target || note != "" {
		t.Fatalf("conversation message went to %s instead of %s (note %q): %v", ans.To, target, note, err)
	}

	// A new request without conversation_id still goes to the lead.
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, Body: "new request"})
	if err != nil || m.To != lead || !strings.Contains(note, "Redirected") {
		t.Fatalf("new request: %+v %q %v", m, note, err)
	}
}

// The same holds for a Repo lead.
func TestRepoLeadRouteReplyReachesParentSender(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var lead, outsider, node string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&lead, &node); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	target, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper',name='Helper' WHERE id=?`, target); err != nil {
		t.Fatal(err)
	}

	req, _, err := s.StoreMessage(protocol.MsgSend{Sender: target, Recipient: outsider, Body: "question"})
	if err != nil {
		t.Fatal(err)
	}
	reply, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, ParentID: req.ID, Body: "answer"})
	if err != nil || reply.To != target || note != "" {
		t.Fatalf("reply went to %s instead of %s (note %q): %v", reply.To, target, note, err)
	}

	// A new request from the same outside session still goes to the lead.
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, Body: "new request"})
	if err != nil || m.To != lead || !strings.Contains(note, "Redirected") {
		t.Fatalf("new request: %+v %q %v", m, note, err)
	}
}

// Repo lead before Team lead. A message to a Repo's own lead session from
// outside stays with that session, even when another agent leads the Team the
// Repo belongs to.
func TestRepoLeadSessionKeepsItsMessageUnderOtherTeamLead(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var repoLead, teamLead string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&repoLead); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&teamLead); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider := ids["outside"]
	teamAgent := protocol.GraphRef{Kind: "agent", ID: "other"}
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &teamAgent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	if got, err := s.ResolveLeadAddress("repo:demo"); err != nil || got != repoLead {
		t.Fatalf("repo lead of demo is %s, want %s: %v", got, repoLead, err)
	}
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: repoLead, Body: "hello"})
	if err != nil || m.To != repoLead || note != "" {
		t.Fatalf("repo lead message went to %s instead of %s (team lead %s, note %q): %v", m.To, repoLead, teamLead, note, err)
	}
}

// A session in a Repo that has a Repo lead goes to that lead, not to the Team
// lead, when the sender is outside the Repo.
func TestNonLeadRepoSessionGoesToRepoLeadNotTeamLead(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var repoLead, node, teamLead string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&repoLead, &node); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&teamLead); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider := ids["outside"]
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	target, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper',name='Helper' WHERE id=?`, target); err != nil {
		t.Fatal(err)
	}
	teamAgent := protocol.GraphRef{Kind: "agent", ID: "other"}
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &teamAgent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, Body: "hello"})
	if err != nil || m.To != repoLead || !strings.Contains(note, "lead of demo") || strings.Contains(note, "lead of Alpha") {
		t.Fatalf("non-lead repo session went to %s instead of repo lead %s (team lead %s, note %q): %v", m.To, repoLead, teamLead, note, err)
	}
}

func TestLeadAddressResolution(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var demo string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&demo); err != nil {
		t.Fatal(err)
	}
	agent := protocol.GraphRef{Kind: "agent", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &agent})
	for _, address := range []string{"repo:demo", "team:Alpha"} {
		got, err := s.ResolveLeadAddress(address)
		if err != nil || got != demo {
			t.Fatalf("%s: %s %v", address, got, err)
		}
	}
	if _, err := s.db.Exec(`UPDATE sessions SET online=0 WHERE id=?`, demo); err != nil {
		t.Fatal(err)
	}
	// An offline lead still has a session to queue for.
	if got, err := s.ResolveLeadAddress("repo:demo"); err != nil || got != demo {
		t.Fatalf("offline lead: %s %v", got, err)
	}
}

// twoRepoLeadSessions makes two offline sessions of the same Repo lead on the
// wake probe's machine and returns them oldest first by last activity.
func twoRepoLeadSessions(t *testing.T, p *wakeProbe) (older, newer string) {
	t.Helper()
	for _, native := range []string{"lead-old", "lead-new"} {
		id, err := p.s.UpsertSession(p.node, protocol.SessionInfo{Harness: "claude", NativeID: native, Repo: protocol.RepoInfo{Project: "demo"}})
		if err != nil {
			t.Fatal(err)
		}
		// Both are sessions of the Repo lead: the second is started for the
		// lead Agent, not left to join as a member (decision 0193 I2).
		if _, err := p.s.db.Exec(`UPDATE sessions SET agent_id=(SELECT lead_agent_id FROM repos WHERE id='demo') WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if err := p.s.SetSessionOffline(p.node, id); err != nil {
			t.Fatal(err)
		}
		if native == "lead-old" {
			older = id
		} else {
			newer = id
		}
	}
	for id, seen := range map[string]time.Time{older: p.s.now().Add(-time.Hour), newer: p.s.now()} {
		if _, err := p.s.db.Exec(`UPDATE sessions SET last_seen=? WHERE id=?`, seen.UnixNano(), id); err != nil {
			t.Fatal(err)
		}
	}
	return older, newer
}

// A repo:<name> send whose lead has no live session queues for the newest
// session of that lead and asks for its wake, like a session-ID send.
func TestRepoAddressQueuesForNewestOfflineLeadSession(t *testing.T) {
	p := newWakeProbe(t)
	older, newest := twoRepoLeadSessions(t, p)
	// With no pin the address keeps its old fallback: the newest session of the
	// lead, so the wake goes there.
	var agent string
	if err := p.s.db.QueryRow(`SELECT agent_id FROM sessions WHERE id=?`, older).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id=?`, agent); err != nil {
		t.Fatal(err)
	}
	got, err := p.s.ResolveLeadAddress("repo:demo")
	if err != nil || got != newest {
		t.Fatalf("resolve repo:demo = %s, want newest session %s: %v", got, newest, err)
	}
	m, _, _, err := p.s.StoreLeadMessage(protocol.MsgSend{Sender: p.from, Recipient: got, LeadAddress: "repo:demo", Body: "hello", Type: protocol.TypeRequest})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != newest || m.State != protocol.StateStored {
		t.Fatalf("message: to %s state %s, want %s stored", m.To, m.State, newest)
	}
	if started := p.g.dispatch(context.Background(), m); !started {
		t.Fatal("dispatch did not start a wake")
	}
	p.expectWake(t, newest)
}

// The same holds for an exact agent name: a live session with that name first,
// otherwise the newest session of the agent.
func TestAgentNameQueuesForNewestOfflineSession(t *testing.T) {
	p := newWakeProbe(t)
	older, newest := twoRepoLeadSessions(t, p)
	if _, err := p.s.db.Exec(`UPDATE sessions SET name='Helper' WHERE id=?`, older); err != nil {
		t.Fatal(err)
	}
	// An Agent name is not a lead address, so clear the pin the first session
	// got at registration: the message is delivered to the session it names.
	var agent string
	if err := p.s.db.QueryRow(`SELECT agent_id FROM sessions WHERE id=?`, older).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id=?`, agent); err != nil {
		t.Fatal(err)
	}
	got, err := p.s.ResolveLeadAddress("Helper")
	if err != nil || got != newest {
		t.Fatalf("resolve Helper = %s, want newest session %s: %v", got, newest, err)
	}
	m, _, _, err := p.s.StoreLeadMessage(protocol.MsgSend{Sender: p.from, Recipient: got, Body: "hello", Type: protocol.TypeRequest})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != newest || m.State != protocol.StateStored {
		t.Fatalf("message: to %s state %s, want %s stored", m.To, m.State, newest)
	}
	if started := p.g.dispatch(context.Background(), m); !started {
		t.Fatal("dispatch did not start a wake")
	}
	p.expectWake(t, newest)
}

// A live lead session is still chosen before an offline one, even when the
// offline session was active more recently.
func TestLiveLeadSessionIsChosenFirst(t *testing.T) {
	p := newWakeProbe(t)
	older, newest := twoRepoLeadSessions(t, p)
	if _, err := p.s.db.Exec(`UPDATE sessions SET online=1,last_seen=? WHERE id=?`, p.s.now().Add(-2*time.Hour).UnixNano(), older); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.db.Exec(`UPDATE sessions SET last_seen=? WHERE id=?`, p.s.now().UnixNano(), newest); err != nil {
		t.Fatal(err)
	}
	got, err := p.s.ResolveLeadAddress("repo:demo")
	if err != nil || got != older {
		t.Fatalf("resolve repo:demo = %s, want live session %s: %v", got, older, err)
	}
}

// A pinned lead session is chosen even when it is offline and another session
// of the lead was active more recently.
func TestPinnedOfflineLeadSessionIsChosenFirst(t *testing.T) {
	p := newWakeProbe(t)
	older, _ := twoRepoLeadSessions(t, p)
	var agent string
	if err := p.s.db.QueryRow(`SELECT agent_id FROM sessions WHERE id=?`, older).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.db.Exec(`UPDATE repos SET lead_agent_id=? WHERE id='demo'`, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id=?`, older, agent); err != nil {
		t.Fatal(err)
	}
	got, err := p.s.ResolveLeadAddress("repo:demo")
	if err != nil || got != older {
		t.Fatalf("resolve repo:demo = %s, want pinned session %s: %v", got, older, err)
	}
}

// Several live sessions with the same name are refused, and the error names
// each one so the sender can pick a session ID.
func TestLeadAddressNameListsEveryLiveSession(t *testing.T) {
	p := newWakeProbe(t)
	var ids []string
	for i, cwd := range []string{"/w/twin-a", "/w/twin-b"} {
		id, err := p.s.UpsertSession(p.node, protocol.SessionInfo{Harness: "claude", NativeID: "twin-" + []string{"a", "b"}[i], Cwd: cwd})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.s.db.Exec(`UPDATE sessions SET name='Twin' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	_, err := p.s.ResolveLeadAddress("Twin")
	if err == nil {
		t.Fatal("two live sessions with one name were accepted")
	}
	for i, id := range ids {
		want := id + " (claude on ha, /w/twin-" + []string{"a", "b"}[i] + ")"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %q", err, want)
		}
	}
}

// A name that has no session at all still fails clearly.
func TestLeadAddressNameWithoutSessionErrors(t *testing.T) {
	p := newWakeProbe(t)
	_, err := p.s.ResolveLeadAddress("ghost")
	if err == nil || !strings.Contains(err.Error(), "no session is named") {
		t.Fatalf("unknown name: %v", err)
	}
}

func TestLeadExplicitRepoAddressStaysWithRepoLead(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var repoLead, teamLead string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&repoLead); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&teamLead); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider := ids["outside"]
	teamAgent := protocol.GraphRef{Kind: "agent", ID: "other"}
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &teamAgent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	m, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: repoLead, LeadAddress: "repo:demo", Body: "hello"})
	if err != nil || m.To != repoLead {
		t.Fatalf("repo address routed to %s instead of %s (team %s): %v", m.To, repoLead, teamLead, err)
	}
	if _, _, _, err = s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: teamLead, LeadAddress: "repo:demo", Body: "forged"}); err == nil {
		t.Fatal("forged lead address accepted")
	}
}

// mergerOfLead makes a new session of the lead's agent the merger of the demo
// project. The merger shares the lead's agent, so only the merger check keeps
// it apart from the lead.
func mergerOfLead(t *testing.T, s *Store, node, lead, native string) string {
	t.Helper()
	var agent string
	if err := s.db.QueryRow(`SELECT agent_id FROM sessions WHERE id=?`, lead).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id=?,last_seen=? WHERE id=?`, agent, s.now().Add(time.Hour).UnixNano(), id); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: node, SessionID: id}, "owner"); err != nil {
		t.Fatal(err)
	}
	return id
}

// A lead-only request must never reach the merger of the lead's project, even
// when the merger is the newest session of the lead's agent. The lead is
// offline here, so the request waits for it instead.
func TestLeadRouteNeverGoesToTheMerger(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var lead, node string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&lead, &node); err != nil {
		t.Fatal(err)
	}
	var outsider string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	target, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper',name='Helper' WHERE id=?`, target); err != nil {
		t.Fatal(err)
	}
	merger := mergerOfLead(t, s, node, lead, "merger")
	if err := s.SetSessionOffline(node, lead); err != nil {
		t.Fatal(err)
	}
	m, _, route, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: target, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != lead || !strings.Contains(route, "Redirected") {
		t.Fatalf("lead request went to %s with route %q, want the pinned lead %s", m.To, route, lead)
	}
	got, err := s.ResolveLeadAddress("repo:demo")
	if err != nil || got == merger {
		t.Fatalf("repo:demo resolved to the merger %s (%v)", got, err)
	}
	if got != lead {
		t.Fatalf("repo:demo = %s, want the offline lead %s", got, lead)
	}
}

// The session that owner asks are redirected to is the lead's, never the
// merger's, live or waiting.
func TestLeadAskSessionIsNeverTheMerger(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var lead, node, agent string
	if err := s.db.QueryRow(`SELECT id,node_id,agent_id FROM sessions WHERE repo_id='demo'`).Scan(&lead, &node, &agent); err != nil {
		t.Fatal(err)
	}
	merger := mergerOfLead(t, s, node, lead, "merger")
	got, _, err := s.leadAskSession(agent)
	if err != nil || got != lead {
		t.Fatalf("live: lead ask session = %s, want the lead %s (%v)", got, lead, err)
	}
	if err := s.SetSessionOffline(node, lead); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.leadAskSession(agent)
	if err != nil || got != lead {
		t.Fatalf("offline: lead ask session = %s, want the waiting lead %s (%v)", got, lead, err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET archived_at=1 WHERE id=?`, lead); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.leadAskSession(agent)
	if err != nil || got == merger {
		t.Fatalf("merger only: lead ask session = %s (%v), want none", got, err)
	}
}
