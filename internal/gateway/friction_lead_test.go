package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Decision 0175: the pinned lead session of an Agent may set the status of
// reports. Any other session is refused and writes nothing.
func TestFrictionMarkByLeadSessionOnly(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	leads, _ := graphSessions(t, s, "demo", "other")
	// typedStore already made a demo session; this second one joins as a member
	// (decision 0193 I2), so it is named for the demo Agent before the pin.
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id='demo' WHERE id=?`, leads["demo"]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id=?`, leads["demo"], "demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='other'`); err != nil {
		t.Fatal(err)
	}
	reportFriction(t, s, "demo", "s_1", protocol.FrictionCI, "the suite flaked")
	all, err := s.FrictionFind(protocol.FrictionQuery{})
	if err != nil || len(all.Entries) != 1 {
		t.Fatalf("stored report: %+v %v", all, err)
	}
	id := all.Entries[0].ID
	mark := protocol.FrictionMarkRequest{IDs: []int64{id}, Status: protocol.FrictionTriaged}
	if _, err := s.MarkFrictionAsLead(leads["other"], mark); err == nil || !strings.Contains(err.Error(), "only a lead session") {
		t.Fatalf("a session that is not a lead: %v", err)
	}
	if got, err := s.FrictionFind(protocol.FrictionQuery{ID: id}); err != nil || got.Entries[0].Status != protocol.FrictionNew {
		t.Fatalf("a refused mark wrote: %+v %v", got.Entries, err)
	}
	res, err := s.MarkFrictionAsLead(leads["demo"], mark)
	if err != nil || res.Marked != 1 {
		t.Fatalf("lead mark: %+v %v", res, err)
	}
	got, err := s.FrictionFind(protocol.FrictionQuery{ID: id})
	if err != nil || len(got.Entries) != 1 {
		t.Fatalf("report after the lead mark: %+v %v", got, err)
	}
	if got.Entries[0].Status != protocol.FrictionTriaged || got.Entries[0].ChangedBy != leads["demo"] {
		t.Fatalf("the lead's mark: %+v", got.Entries[0])
	}
}

// Decision 0175: a worker never sets the status of a report, even when a pin
// names its session as the lead of an Agent.
func TestFrictionMarkRefusesWorkerSession(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	leads, _ := graphSessions(t, s, "demo")
	if _, err := s.db.Exec(`UPDATE sessions SET worker='a_worker' WHERE id=?`, leads["demo"]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='demo'`, leads["demo"]); err != nil {
		t.Fatal(err)
	}
	reportFriction(t, s, "demo", "s_1", protocol.FrictionCI, "the suite flaked")
	all, err := s.FrictionFind(protocol.FrictionQuery{})
	if err != nil || len(all.Entries) != 1 {
		t.Fatalf("stored report: %+v %v", all, err)
	}
	mark := protocol.FrictionMarkRequest{IDs: []int64{all.Entries[0].ID}, Status: protocol.FrictionRead}
	if _, err := s.MarkFrictionAsLead(leads["demo"], mark); err == nil || !strings.Contains(err.Error(), "only a lead session") {
		t.Fatalf("a worker session marked a report: %v", err)
	}
}

// A refusal in a friction frame reaches the caller instead of being dropped
// behind a nil error.
func TestFrictionMarkFrameReturnsRefusal(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	leads, _ := graphSessions(t, s, "demo", "other")
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='demo'`, leads["demo"]); err != nil {
		t.Fatal(err)
	}
	reportFriction(t, s, "demo", "s_1", protocol.FrictionCI, "the suite flaked")
	all, err := s.FrictionFind(protocol.FrictionQuery{})
	if err != nil || len(all.Entries) != 1 {
		t.Fatalf("stored report: %+v %v", all, err)
	}
	raw, err := json.Marshal(protocol.FrictionMarkCall{SessionID: leads["other"],
		FrictionMarkRequest: protocol.FrictionMarkRequest{IDs: []int64{all.Entries[0].ID}, Status: protocol.FrictionRead}})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s}
	_, ok, err := g.handleFriction(&nodeConn{id: "h1"}, protocol.FrameFrictionMark, raw)
	if !ok {
		t.Fatal("friction mark frame not handled")
	}
	if err == nil || !strings.Contains(err.Error(), "only a lead session") {
		t.Fatalf("mark by a non-lead session: %v", err)
	}
}
