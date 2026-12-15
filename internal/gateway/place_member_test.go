package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// memberRig is the repo "demo", led by the agent "demo" (session lead, named
// demo-lead), with a second agent "helper" as its member.
type memberRig struct {
	s            *Store
	lead, member string
}

func newMemberRig(t *testing.T) memberRig {
	t.Helper()
	s := typedStore(t)
	r := memberRig{s: s}
	var node string
	if err := s.db.QueryRow(`SELECT id,node_id FROM sessions WHERE repo_id='demo'`).Scan(&r.lead, &node); err != nil {
		t.Fatal(err)
	}
	if err := s.AddNode("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	var err error
	if r.member, err = s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}}); err != nil {
		t.Fatal(err)
	}
	for _, q := range [][]any{
		{`UPDATE sessions SET agent_id='helper',name='Helper' WHERE id=?`, r.member},
		{`UPDATE sessions SET name='demo-lead' WHERE id=?`, r.lead},
		{`UPDATE agents SET lead_session=? WHERE id='demo'`, r.lead},
	} {
		if _, err = s.db.Exec(q[0].(string), q[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.SetCharter("demo", "purpose", "Sells things.", "owner"); err != nil {
		t.Fatal(err)
	}
	return r
}

// A member of a repo that has a lead is told that lead in
// its lead line and in the line that sends owner questions up.
func TestMemberOfRepoWithLeadNamesTheRepoLead(t *testing.T) {
	t.Parallel()
	r := newMemberRig(t)
	got, err := r.s.placeText(r.member)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Your lead: demo-lead.", "Owner questions go to demo-lead."} {
		if !strings.Contains(got, want) {
			t.Fatalf("member place lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "led by") || strings.Contains(got, "Merges:") {
		t.Fatalf("member place:\n%s", got)
	}
	// The repo lead's lead is the CTO.
	lead, err := r.s.placeText(r.lead)
	if err != nil || !strings.Contains(lead, "Your lead: the CTO.") {
		t.Fatalf("repo lead place: %q %v", lead, err)
	}
}

// A member of a repo that has a lead is told to hand its branch to that lead.
// The repo lead and a merger merge themselves, so they are told no hand-off.
func TestOnlyAMemberIsToldToHandItsBranchToItsLead(t *testing.T) {
	t.Parallel()
	r := newMemberRig(t)
	const handOff = "Hand your branch to your lead, demo-lead, who merges."
	lead, err := r.s.contextText(r.lead)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lead, "Hand your branch") {
		t.Fatalf("repo lead context tells the lead to hand off: %q", lead)
	}
	member, err := r.s.contextText(r.member)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(member, handOff) {
		t.Fatalf("member context:\n%s", member)
	}
}

// A merger holds the merge right of its repo, so it is not told to hand its
// branch to the lead.
func TestMergerIsNotToldToHandItsBranchOff(t *testing.T) {
	t.Parallel()
	r := newMemberRig(t)
	if _, err := r.s.db.Exec(`UPDATE agents SET role='merger' WHERE id='helper'`); err != nil {
		t.Fatal(err)
	}
	got, err := r.s.contextText(r.member)
	if err != nil || strings.Contains(got, "Hand your branch") {
		t.Fatalf("merger context: %q %v", got, err)
	}
}

// A lead pin whose session is archived or replaced leads nobody, so the member
// is not told to hand work to it.
func TestMemberIgnoresAnArchivedOrReplacedLeadPin(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{
		"archived": `UPDATE sessions SET archived_at=1 WHERE id=?`,
		"replaced": `UPDATE sessions SET replaced_by='s_new' WHERE id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newMemberRig(t)
			if _, err := r.s.db.Exec(set, r.lead); err != nil {
				t.Fatal(err)
			}
			lead, _, err := r.s.memberLead(r.member)
			if err != nil || lead != "" {
				t.Fatalf("memberLead = %q, %v; want none", lead, err)
			}
			got, err := r.s.contextText(r.member)
			if err != nil || strings.Contains(got, "Hand your branch to your lead") {
				t.Fatalf("member context still names a gone lead: %q %v", got, err)
			}
		})
	}
}
