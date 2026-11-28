package gateway

import (
	"reflect"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// teamLines shows each Team history row on one line, so a test compares a
// whole view in order. An empty field shows as "-", a JSON snapshot as "{json}".
func teamLines(history []protocol.TeamChange) []string {
	out := []string{}
	for _, h := range history {
		member := "-"
		if h.Member != nil {
			member = h.Member.Kind + ":" + h.Member.ID
		}
		out = append(out, strings.Join([]string{h.Action, teamShown(h.TeamID), teamShown(h.OldTeamID), member, teamShown(h.OldValue), teamShown(h.NewValue), h.By}, "|"))
	}
	return out
}

func teamShown(v string) string {
	switch {
	case v == "":
		return "-"
	case strings.HasPrefix(v, "{"):
		return "{json}"
	}
	return v
}

// TestTeamChangesAreOneGraphRowEach: an owner's Team change is one graph_history
// row, the same as a CTO's. team_history is no longer written.
func TestTeamChangesAreOneGraphRowEach(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha"})
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &repo})
	lead := protocol.GraphRef{Kind: "agent", ID: "demo"}
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "team", ID: "alpha"}, Lead: &lead}, "owner", false); err != nil {
		t.Fatal(err)
	}
	teamWrite(t, s, protocol.TeamWrite{Action: "rename", ID: "alpha", Name: "Renamed", ExpectName: "Alpha"})

	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM graph_history WHERE type IN ('team','team_undo','lead') AND actor='owner'`).Scan(&rows); err != nil || rows != 4 {
		t.Fatalf("owner Team changes in graph_history: %d rows, %v; want one row per change", rows, err)
	}
	h, err := s.TeamHistory("alpha", 100)
	want := []string{
		"rename|alpha|-|-|{json}|{json}|owner",
		"lead|alpha|-|-|-|demo|owner",
		"membership|alpha|-|repo:demo|-|alpha|owner",
		"create|alpha|-|-|-|{json}|owner",
	}
	if err != nil || !reflect.DeepEqual(teamLines(h), want) {
		t.Fatalf("history: %q, %v; want %q", teamLines(h), err, want)
	}
}

// TestTeamHistoryViewAfterMoveAndUndo pins the view of a move and its undo. A
// move shows in both Teams, and the undo of it is an "undo" row in both.
func TestTeamHistoryViewAfterMoveAndUndo(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	for _, q := range []protocol.TeamWrite{
		{Action: "create", ID: "alpha", Name: "Alpha"},
		{Action: "membership", ID: "alpha", Member: &repo},
		{Action: "create", ID: "beta", Name: "Beta"},
		{Action: "membership", ID: "beta", Member: &repo, ExpectTeam: "alpha"},
	} {
		if err := s.WriteTeam(q, "cto"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.GraphUndo(0, "owner"); err != nil {
		t.Fatal(err)
	}
	if team, err := s.MemberTeam(repo); err != nil || team != "alpha" {
		t.Fatalf("member after undo: %q, %v", team, err)
	}
	move := []string{
		"undo|alpha|beta|repo:demo|beta|alpha|owner",
		"membership|beta|alpha|repo:demo|alpha|beta|cto",
	}
	alpha, err := s.TeamHistory("alpha", 100)
	wantAlpha := append(append([]string{}, move...),
		"membership|alpha|-|repo:demo|-|alpha|cto",
		"create|alpha|-|-|-|{json}|cto")
	if err != nil || !reflect.DeepEqual(teamLines(alpha), wantAlpha) {
		t.Fatalf("alpha history: %q, %v; want %q", teamLines(alpha), err, wantAlpha)
	}
	beta, err := s.TeamHistory("beta", 100)
	wantBeta := append(append([]string{}, move...), "create|beta|-|-|-|{json}|cto")
	if err != nil || !reflect.DeepEqual(teamLines(beta), wantBeta) {
		t.Fatalf("beta history: %q, %v; want %q", teamLines(beta), err, wantBeta)
	}
}

// TestBotRevokeIsOneTeamGraphRow: revoking a bot takes it out of its Team with
// one graph_history row, written by the revoke trigger.
func TestBotRevokeIsOneTeamGraphRow(t *testing.T) {
	t.Parallel()
	s, app := botAgentFixture(t)
	bot := protocol.GraphRef{Kind: "agent", ID: app.ID}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "forge", Name: "forge"})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "forge", Member: &bot})
	if err := s.RevokeApp(app.ID); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM graph_history WHERE type='team' AND actor='apps'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("revoke rows in graph_history: %d, %v; want 1", rows, err)
	}
	h, err := s.TeamHistory("forge", 100)
	want := []string{
		"membership|-|forge|agent:" + app.ID + "|forge|-|apps",
		"membership|forge|-|agent:" + app.ID + "|-|forge|owner",
		"create|forge|-|-|-|{json}|owner",
	}
	if err != nil || !reflect.DeepEqual(teamLines(h), want) {
		t.Fatalf("forge history: %q, %v; want %q", teamLines(h), err, want)
	}
}
