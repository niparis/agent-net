package gateway

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// bindingRig is a gateway over a store with two sessions. changed counts the
// charter.changed broadcasts the store asks for. The first check after a start
// has no fingerprint to compare with and notifies once, so the rig takes it.
type bindingRig struct {
	g       *Gateway
	s       *Store
	nc      *nodeConn
	node    string
	owner   string
	demo    protocol.SessionInfo
	other   string
	changed atomic.Int32
}

func copyRig(t *testing.T) (s *Store, node, owner, demo, other string) {
	t.Helper()
	s, _ = newTestStore(t)
	ids, node := graphSessions(t, s, "demo", "other")
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "owner", NativeID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("lead", "owner"); err != nil {
		t.Fatal(err)
	}
	return s, node, owner, ids["demo"], ids["other"]
}

func newBindingRig(t *testing.T) *bindingRig {
	t.Helper()
	s, node, owner, demo, other := copyRig(t)
	r := &bindingRig{g: &Gateway{store: s, conns: map[string]*nodeConn{}}, s: s, node: node, owner: owner, other: other,
		nc: &nodeConn{id: node}}
	r.demo = protocol.SessionInfo{Harness: "claude", NativeID: "n-demo", Cwd: "/w/demo", Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}}
	_ = demo
	s.charterHook = func() { r.changed.Add(1) }
	_ = s.bindingWrote(true, nil)
	r.changed.Store(0)
	return r
}

func (r *bindingRig) send(t *testing.T, typ string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.g.handle(context.Background(), r.nc, typ, raw); err != nil {
		t.Fatalf("%s: %v", typ, err)
	}
}

func (r *bindingRig) wantChanged(t *testing.T, step string, want int32) {
	t.Helper()
	if got := r.changed.Swap(0); got != want {
		t.Fatalf("%s sent %d charter.changed, want %d", step, got, want)
	}
}

// Only a change of a session's binding (agent, repo, project, node, archive)
// tells the daemons to drop their cached policy. A busy/idle flip, a heartbeat,
// a repeat sync and a repeat announce must not: each would wipe the cache of
// every daemon and bring back the policy.get calls the cache exists to save.
func TestOnlyABindingChangeSendsCharterChanged(t *testing.T) {
	t.Parallel()
	r := newBindingRig(t)
	busy, idle := r.demo, r.demo
	busy.Status, idle.Status = "busy", "idle"

	r.send(t, "session.upsert", protocol.SessionUpsert{Session: busy})
	// The first report may bind the session (a default agent); it is the baseline.
	r.changed.Store(0)
	r.send(t, "session.upsert", protocol.SessionUpsert{Session: idle})
	r.send(t, "session.upsert", protocol.SessionUpsert{Session: busy})
	r.wantChanged(t, "status-only reports", 0)
	busy.PID = 4242 // a heartbeat moves the activity, not the binding
	r.send(t, "session.upsert", protocol.SessionUpsert{Session: busy})
	r.wantChanged(t, "a heartbeat", 0)

	sync := protocol.SessionSync{Sessions: []protocol.SessionInfo{busy}}
	r.send(t, "session.sync", sync)
	r.changed.Store(0)
	r.send(t, "session.sync", sync)
	r.wantChanged(t, "a repeat sync", 0)

	r.send(t, "profile.announce", protocol.ProfileAnnounce{SessionID: r.other, Project: "other", Task: "one"})
	r.changed.Store(0)
	r.send(t, "profile.announce", protocol.ProfileAnnounce{SessionID: r.other, Project: "other", Task: "two"})
	r.wantChanged(t, "a repeat announce", 0)

	otherInfo := protocol.SessionInfo{Harness: "claude", NativeID: "n-other", Cwd: "/w/other", Repo: protocol.RepoInfo{Root: "/w/other", Project: "other"}}
	r.send(t, "session.upsert", protocol.SessionUpsert{Session: otherInfo}) // online, so its agent can change
	r.changed.Store(0)
	if _, err := r.s.setSessionAgent(r.node, protocol.SessionAgentSetRequest{Owner: r.owner, SessionID: r.other, Agent: "lead"}); err != nil {
		t.Fatal(err)
	}
	r.wantChanged(t, "rebinding a session's agent", 1)
	if _, err := r.s.setSessionAgent(r.node, protocol.SessionAgentSetRequest{Owner: r.owner, SessionID: r.other, Agent: "no-such-agent"}); err == nil {
		t.Fatal("rebinding to an unknown agent succeeded")
	}
	r.wantChanged(t, "a refused rebind", 0)
}

// A lead handover changes which session leads an agent, so the daemons read
// policy again.
func TestALeadHandoverSendsCharterChanged(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	solo := agentSession(t, s, "demo", "solo")
	var changed atomic.Int32
	s.charterHook = func() { changed.Add(1) }
	_ = s.bindingWrote(true, nil)
	changed.Store(0)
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
	if changed.Load() != 1 {
		t.Fatalf("a lead handover sent %d charter.changed, want 1", changed.Load())
	}
}

// Archiving a session changes its binding, so the daemons read policy again. A
// dry run writes nothing and tells nobody.
func TestArchivingASessionSendsCharterChanged(t *testing.T) {
	t.Parallel()
	r := newBindingRig(t)
	if err := r.s.SetSessionOffline(r.node, r.other); err != nil { // only an offline session can be archived
		t.Fatal(err)
	}
	r.changed.Store(0)
	if _, err := r.s.ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{r.other}, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	r.wantChanged(t, "a dry-run archive", 0)
	if _, err := r.s.ArchiveSessions(protocol.SessionsArchiveRequest{IDs: []string{r.other}}); err != nil {
		t.Fatal(err)
	}
	r.wantChanged(t, "archiving a session", 1)
}

// A machine going offline sends charter.changed when an agent's lead moves to
// a session on another machine, and nothing when no lead moves.
func TestNodeOfflineSendsCharterChangedOnlyWhenALeadMoves(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	solo := agentSession(t, s, "demo", "solo")
	var node1 string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, solo).Scan(&node1); err != nil {
		t.Fatal(err)
	}
	node2, _, err := s.CreateNode("h2", "linux")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.UpsertSession(node2, protocol.SessionInfo{Harness: "claude", NativeID: "n-solo-2", Cwd: "/w/demo",
		Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id='solo' WHERE id=?`, second); err != nil {
		t.Fatal(err)
	}
	var changed atomic.Int32
	s.charterHook = func() { changed.Add(1) }
	_ = s.bindingWrote(true, nil)
	changed.Store(0)

	if err := s.SetNodeOffline(node2); err != nil {
		t.Fatal(err)
	}
	if changed.Load() != 0 {
		t.Fatalf("a machine going offline with no lead on it sent %d charter.changed, want 0", changed.Load())
	}
	before := agentLeadSession(t, s, "solo")
	if err := s.SetNodeOffline(node1); err != nil {
		t.Fatal(err)
	}
	moved := agentLeadSession(t, s, "solo") != before
	if got, want := changed.Load() > 0, moved; got != want {
		t.Fatalf("lead moved=%v but charter.changed sent=%v (lead %q -> %q)", moved, got, before, agentLeadSession(t, s, "solo"))
	}
	t.Logf("lead moved on offline: %v", moved)
}
