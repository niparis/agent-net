package gateway

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestLeadAddressResolution(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	var demo string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&demo); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ResolveLeadAddress("repo:demo"); err != nil || got != demo {
		t.Fatalf("repo:demo: %s %v", got, err)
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
	s := typedStore(t)
	var repoLead, peer string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&repoLead); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	outsider := ids["outside"]
	m, _, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: repoLead, LeadAddress: "repo:demo", Body: "hello"})
	if err != nil || m.To != repoLead {
		t.Fatalf("repo address routed to %s instead of %s : %v", m.To, repoLead, err)
	}
	if _, _, _, err = s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: peer, LeadAddress: "repo:demo", Body: "forged"}); err == nil {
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
func TestLeadAskSessionIsNeverTheMerger(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	var lead, node, agent string
	if err := s.db.QueryRow(`SELECT id,node_id,agent_id FROM sessions WHERE repo_id='demo'`).Scan(&lead, &node, &agent); err != nil {
		t.Fatal(err)
	}
	merger := mergerOfLead(t, s, node, lead, "merger")
	got, err := resolveLeadSession(s.db, agent, "", s.now())
	if err != nil || got != lead {
		t.Fatalf("live: lead ask session = %s, want the lead %s (%v)", got, lead, err)
	}
	if err := s.SetSessionOffline(node, lead); err != nil {
		t.Fatal(err)
	}
	got, err = resolveLeadSession(s.db, agent, "", s.now())
	if err != nil || got != lead {
		t.Fatalf("offline: lead ask session = %s, want the waiting lead %s (%v)", got, lead, err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET archived_at=1 WHERE id=?`, lead); err != nil {
		t.Fatal(err)
	}
	got, err = resolveLeadSession(s.db, agent, "", s.now())
	if (err != nil && err != sql.ErrNoRows) || got == merger {
		t.Fatalf("merger only: lead ask session = %s (%v), want none", got, err)
	}
}
