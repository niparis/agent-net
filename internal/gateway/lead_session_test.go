package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoForTest registers the one CTO session of a store and returns it.
func ctoForTest(t *testing.T, s *Store, node string) string {
	t.Helper()
	cto, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	return cto
}

// secondSessionOf makes another session of the Agent that owns the session.
func secondSessionOf(t *testing.T, s *Store, lead, native string) string {
	t.Helper()
	var agent, repo, node string
	if err := s.db.QueryRow(`SELECT COALESCE(agent_id,''),COALESCE(repo_id,''),node_id FROM sessions WHERE id=?`, lead).Scan(&agent, &repo, &node); err != nil {
		t.Fatal(err)
	}
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Name: native,
		Repo: protocol.RepoInfo{Root: "/w/" + repo, Project: repo}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, agent, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The live tenebrae case: two sessions of one lead Agent, one pinned. Only the
// pinned session is told it leads, and only it receives a redirect.
func TestOnlyPinnedLeadSessionLeads(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	second := secondSessionOf(t, r.s, r.lead, "homelab-agent 2")
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, r.lead); err != nil {
		t.Fatal(err)
	}
	if got, err := r.s.placeText(r.lead); err != nil || !strings.Contains(got, "You lead repo demo.") {
		t.Fatalf("pinned lead place: %q %v", got, err)
	}
	got, err := r.s.placeText(second)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "You lead") {
		t.Fatalf("the second session was told it leads: %q", got)
	}
	if !strings.Contains(got, "Your lead: forge-lead.") {
		t.Fatalf("the second session is not told its lead session: %q", got)
	}
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: second, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.lead {
		t.Fatalf("message went to %s, want the pinned session %s (note %q)", m.To, r.lead, note)
	}
	if !strings.Contains(m.Body, "You lead ") {
		t.Fatalf("the pinned session was not told it leads: %q", m.Body)
	}
}

// With no pin nothing is the lead: the request is delivered as addressed and
// the receipt says the lead has no lead session.
func TestLeadWithoutPinDeliversAsAddressed(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	second := secondSessionOf(t, r.s, r.lead, "homelab-agent 2")
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='other'`); err != nil {
		t.Fatal(err)
	}
	if got, err := r.s.placeText(second); err != nil || strings.Contains(got, "You lead") {
		t.Fatalf("unpinned session place: %q %v", got, err)
	}
	m, _, note, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outside, Recipient: second, Body: "deploy it"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != second || !strings.Contains(note, "no lead session") || strings.Contains(note, "Redirected") {
		t.Fatalf("message went to %s with note %q", m.To, note)
	}
}

// The session list's star follows the pin: only the pinned session of a lead
// Agent carries repo_lead and team_lead.
func TestOnlyPinnedLeadSessionCarriesTheLeadFlags(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	lead := sessionID(t, s, "n-demo")
	second := secondSessionOf(t, s, lead, "demo-second")
	agent := protocol.GraphRef{Kind: "agent", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &agent})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &protocol.GraphRef{Kind: "repo", ID: "demo"}})
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='demo'`, lead); err != nil {
		t.Fatal(err)
	}
	pinned, _, err := s.Agent(lead)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.Agent(second)
	if err != nil {
		t.Fatal(err)
	}
	if !pinned.RepoLead {
		t.Fatalf("pinned session lacks the repo lead flag")
	}
	if other.RepoLead {
		t.Fatalf("the second session carries the repo lead flag")
	}
}

// The automatic default gives a second session in a project the project's
// member agent while the pinned lead is live. Explicit start reservations and
// session_agent_set calls still succeed and keep the lead pin on the lead.
func TestOnlyPinnedLeadSessionGetsLeadAgentID(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("homelab", "linux")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddProjects(node, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: "homelab-agent", Path: "/srv/homelab"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("homelab-lead", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id='homelab-lead' WHERE id='homelab-agent'`); err != nil {
		t.Fatal(err)
	}
	// First session becomes the pinned lead of homelab-lead.
	lead, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "lead",
		Repo: protocol.RepoInfo{Root: "/srv/homelab", Project: "homelab-agent"}})
	if err != nil {
		t.Fatal(err)
	}
	leadView, ok, err := s.Agent(lead)
	if err != nil || !ok || leadView.AgentID != "homelab-lead" || !leadView.RepoLeadExplicit {
		t.Fatalf("first session: %+v %v", leadView, err)
	}
	// A second live session registering in the same repo gets the project's
	// member agent (homelab-agent), not homelab-lead.
	second, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "storage",
		Repo: protocol.RepoInfo{Root: "/srv/homelab", Project: "homelab-agent"}})
	if err != nil {
		t.Fatal(err)
	}
	secondView, ok, err := s.Agent(second)
	if err != nil || !ok || secondView.AgentID != "homelab-agent" {
		t.Fatalf("second session agent_id = %q, want homelab-agent", secondView.AgentID)
	}
	// Explicit start reservation for homelab-lead while lead is live succeeds.
	if err := s.ReserveSessionAgent(node, protocol.SessionAgentReservation{
		Owner: owner, AgentID: "homelab-lead", Harness: "claude", NativeID: "third",
	}); err != nil {
		t.Fatalf("ReserveSessionAgent for taken lead agent: %v", err)
	}
	// Explicit bind of second live session to homelab-lead succeeds and keeps
	// the lead pin on the pinned lead.
	if _, err := s.setSessionAgent(node, protocol.SessionAgentSetRequest{
		Owner: owner, SessionID: second, Agent: "homelab-lead",
	}); err != nil {
		t.Fatalf("setSessionAgent for taken lead agent: %v", err)
	}
	secondView, ok, err = s.Agent(second)
	if err != nil || !ok || secondView.AgentID != "homelab-lead" || secondView.RepoLeadExplicit {
		t.Fatalf("second session after explicit bind: %+v %v", secondView, err)
	}
	if got := agentLeadSession(t, s, "homelab-lead"); got != lead {
		t.Fatalf("lead_session moved to %q, want %q", got, lead)
	}
}

// A lead_set that names an Agent with exactly one session pins that session.
func TestLeadSetAgentPinsItsOnlySession(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	solo := agentSession(t, s, "demo", "solo")
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='solo'`); err != nil {
		t.Fatal(err)
	}
	agent := protocol.GraphRef{Kind: "agent", ID: "solo"}
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &agent}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "solo"); got != solo {
		t.Fatalf("solo lead_session=%q, want %q", got, solo)
	}
}

// A lead_set that names an Agent with several live sessions pins one by the
// I1 order of decision 0193 (here the one the owner used last) and asks the
// CTO nothing. A lead_set naming a session still overrides the choice.
func TestLeadSetAgentWithSeveralSessionsPinsByTheRule(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	first := agentSession(t, s, "demo", "multi")
	second := secondSessionOf(t, s, first, "multi-two")
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='multi'`); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOwnerUse(second); err != nil {
		t.Fatal(err)
	}
	agent := protocol.GraphRef{Kind: "agent", ID: "multi"}
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &agent}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "multi"); got != second {
		t.Fatalf("multi lead_session=%q, want %q, the session the owner used last", got, second)
	}
	override := protocol.GraphRef{Kind: "session", ID: first}
	if err := s.SetLead(protocol.LeadSetRequest{Ref: agent, Lead: &override}, "cto", false); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "multi"); got != first {
		t.Fatalf("after the CTO override lead_session=%q, want %q", got, first)
	}
}

// A new session of a lead Agent leaves an existing pin alone.
func TestNewSessionKeepsTheLeadPin(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, r.lead); err != nil {
		t.Fatal(err)
	}
	secondSessionOf(t, r.s, r.lead, "homelab-agent 2")
	if got := agentLeadSession(t, r.s, "other"); got != r.lead {
		t.Fatalf("pin moved to %q, want %q", got, r.lead)
	}
}

// The first session of a lead Agent with no pin is pinned when it appears.
func TestFirstSessionPinsTheLeadAgent(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	if err := s.GraphLifecycle("agent.create", protocol.GraphLifecycleRequest{Name: "solo"}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES('solo','solo',0,0,'solo')`); err != nil {
		t.Fatal(err)
	}
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions LIMIT 1`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "solo-main", Repo: protocol.RepoInfo{Root: "/w/solo", Project: "solo"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "solo"); got != id {
		t.Fatalf("solo lead_session=%q, want the new session %q", got, id)
	}
}

// A lead session that was archived while offline takes its place back when
// the same conversation registers again. This is how Agent gemini was left
// with a live session and no lead: its temporary folder made the auto archive
// take the offline session at once, and the resume did not keep the lead.
func TestResumedArchivedLeadSessionTakesItsPlace(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	live := agentSession(t, s, "demo", "gemini")
	if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id='gemini' WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	if err := s.keepLeadOfSessionTx(s.db, live); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "gemini"); got != live {
		t.Fatalf("lead_session=%q, want the session %q", got, live)
	}
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, live).Scan(&node); err != nil {
		t.Fatal(err)
	}
	// A session in a temporary folder is archived at once when it is offline.
	if _, err := s.db.Exec(`UPDATE sessions SET cwd='/tmp/gemini' WHERE id=?`, live); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionOffline(node, live); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AutoArchiveSessions(); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "gemini"); got != "" {
		t.Fatalf("the archived session is still pinned: %q", got)
	}
	back, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "writes-gemini-demo",
		Cwd: "/tmp/gemini", Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if back != live {
		t.Fatalf("the resume made session %q, want %q", back, live)
	}
	if got := agentLeadSession(t, s, "gemini"); got != live {
		t.Fatalf("lead_session=%q after the resume, want %q", got, live)
	}
}

// A short restart of the only session of a lead Agent leaves the lead where it
// was: the session goes offline and comes back, and the pin is still its own.
func TestShortRestartOfTheOnlyLeadSessionKeepsTheLead(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	live := agentSession(t, s, "demo", "gemini")
	if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id='gemini' WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	if err := s.keepLeadOfSessionTx(s.db, live); err != nil {
		t.Fatal(err)
	}
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, live).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionOffline(node, live); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "gemini"); got != live {
		t.Fatalf("the offline session lost the lead: %q", got)
	}
	back, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "writes-gemini-demo",
		Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "gemini"); back != live || got != live {
		t.Fatalf("after the restart session=%q lead_session=%q, want %q for both", back, got, live)
	}
}

// Archiving the pinned session hands the lead to the live session left, in
// the same transaction (decision 0193 I1).
func TestArchivingThePinnedLeadSessionPicksTheNext(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	var node string
	if err := r.s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	second := secondSessionOf(t, r.s, r.lead, "homelab-agent 2")
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, r.lead); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(node, r.lead); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{r.lead}}); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, r.s, "other"); got != second {
		t.Fatalf("lead_session=%q after the archive, want the live session %q", got, second)
	}
}

// Archiving the pinned session with no other session clears the pin.
func TestArchivingTheOnlyLeadSessionClearsThePin(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	var node string
	if err := r.s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, r.lead); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(node, r.lead); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{r.lead}}); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, r.s, "other"); got != "" {
		t.Fatalf("archived session still pinned: %q", got)
	}
}

// The live homelab-lead shape: one live session and one offline leftover of the
// same Agent, nothing pinned. A lead_set that names the Agent pins the live
// session; the leftover does not make the CTO decide.
func TestLeadSetPinsTheOneOnlineSessionOverOfflineLeftover(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions LIMIT 1`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	ctoForTest(t, s, node)
	live := agentSession(t, s, "demo", "homelab")
	leftover := secondSessionOf(t, s, live, "homelab-old")
	if err := s.SetSessionOffline(node, leftover); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='homelab'`); err != nil {
		t.Fatal(err)
	}
	agent := protocol.GraphRef{Kind: "agent", ID: "homelab"}
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &agent}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "homelab"); got != live {
		t.Fatalf("homelab lead_session=%q, want the online session %q", got, live)
	}
}

// The automatic pin takes the same choice: when the only online session of an
// unpinned lead Agent is registered, the offline leftover does not block the pin.
func TestAutomaticPinTakesTheOneOnlineSessionOverOfflineLeftover(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions LIMIT 1`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	live := agentSession(t, s, "demo", "homelab-auto")
	leftover := secondSessionOf(t, s, live, "homelab-auto-old")
	if err := s.SetSessionOffline(node, leftover); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='homelab-auto'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id='homelab-auto' WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	if err := s.keepLeadOfSessionTx(s.db, live); err != nil {
		t.Fatal(err)
	}
	if got := agentLeadSession(t, s, "homelab-auto"); got != live {
		t.Fatalf("homelab-auto lead_session=%q, want the online session %q", got, live)
	}
}

// A conversation agy's data names as a subagent was registered before agy
// wrote its parent, and took the lead seat of an empty Agent. The daemon takes
// it back: the session goes offline and archived, and the seat is released, so
// a resume of the lead no longer opens a subagent conversation.
func TestSubagentSessionGivesUpTheLeadSeat(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	var node string
	if err := r.s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, r.lead).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET harness='agy', online=1 WHERE id=?`, r.lead); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='other'`, r.lead); err != nil {
		t.Fatal(err)
	}
	if err := r.s.ArchiveSubagentSession("another-node", r.lead); err == nil {
		t.Fatal("a machine that does not hold the session archived it")
	}
	if got := agentLeadSession(t, r.s, "other"); got != r.lead {
		t.Fatalf("a refused request moved the seat to %q", got)
	}
	if err := r.s.ArchiveSubagentSession(node, r.lead); err != nil {
		t.Fatal(err)
	}
	var online, archived bool
	if err := r.s.db.QueryRow(`SELECT online<>0, archived_at<>0 FROM sessions WHERE id=?`, r.lead).Scan(&online, &archived); err != nil {
		t.Fatal(err)
	}
	if online || !archived {
		t.Fatalf("subagent session online=%v archived=%v, want offline and archived", online, archived)
	}
	if got := agentLeadSession(t, r.s, "other"); got != "" {
		t.Fatalf("the subagent still holds the lead seat: %q", got)
	}
	// Asking again is not an error: the daemon retries until the gateway answers.
	if err := r.s.ArchiveSubagentSession(node, r.lead); err != nil {
		t.Fatal(err)
	}
}
