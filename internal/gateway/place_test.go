package gateway

import (
	"strings"
	"testing"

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
	s := typedStore(t)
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
		"Your lead: the CTO. Owner questions go to the CTO."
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

func TestDirectDeliveryRetryKeepsRecipient(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	q := protocol.MsgSend{Sender: r.outside, Recipient: r.member, Body: "please ingest", IdempotencyKey: "k1"}
	first, created, note, err := r.s.StoreLeadMessage(q)
	if err != nil || !created || first.To != r.member || first.Body != q.Body || note != "" {
		t.Fatalf("first delivery = %+v, created=%v, note=%q, err=%v", first, created, note, err)
	}
	again, created, note, err := r.s.StoreLeadMessage(q)
	if err != nil || created || again.ID != first.ID || again.To != r.member || again.Body != q.Body || note != "" {
		t.Fatalf("retry = %+v, created=%v, note=%q, err=%v", again, created, note, err)
	}
}
