package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func scopeSet(node, kind, over, note string) protocol.ScopeSetRequest {
	return protocol.ScopeSetRequest{Node: node, Kind: kind, Over: over, Note: note}
}

func TestScopeSetRefusesUnknownKind(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	_, err := s.SetScope(scopeSet("demo", "approve", "all", ""), "owner", false)
	if err == nil || !strings.Contains(err.Error(), "unknown scope kind") {
		t.Fatalf("unknown kind: %v", err)
	}
}

func TestScopeSetRefusesBadOver(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha"})
	for _, over := range []string{"", "everything", "repo:", "repo: demo", "machine:demo", "team:nope", "repo:nope", "agent:nope"} {
		if _, err := s.SetScope(scopeSet("demo", protocol.ScopeMerge, over, ""), "owner", false); err == nil {
			t.Errorf("over %q accepted", over)
		}
	}
	if _, err := s.SetScope(scopeSet("nope", protocol.ScopeMerge, "all", ""), "owner", false); err == nil {
		t.Error("unknown node accepted")
	}
	for _, over := range []string{"all", "team:alpha", "repo:demo", "agent:other"} {
		if _, err := s.SetScope(scopeSet("demo", protocol.ScopeMerge, over, ""), "owner", false); err != nil {
			t.Errorf("over %q: %v", over, err)
		}
	}
}

func TestScopeWritesNeedOwner(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	for _, actor := range []string{"CTO (minor)", "agent"} {
		if _, err := s.SetScope(scopeSet("demo", protocol.ScopeReview, "repo:demo", ""), actor, false); err == nil {
			t.Errorf("%s set a scope", actor)
		}
	}
}

func TestScopeSetAndRemoveReturnRows(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	row, err := s.SetScope(scopeSet("demo", protocol.ScopeReview, "repo:other", " reviews its consumer "), "cto", false)
	want := protocol.Scope{Node: "demo", Kind: protocol.ScopeReview, Over: "repo:other", Note: "reviews its consumer", SetBy: "cto", SetAt: s.now().UnixNano()}
	if err != nil || row != want {
		t.Fatalf("set: %+v %v", row, err)
	}
	stored, err := s.NodeScopes("demo")
	if err != nil || len(stored) != 1 || stored[0] != want {
		t.Fatalf("stored: %+v %v", stored, err)
	}
	removed, err := s.RemoveScope(scopeSet("demo", protocol.ScopeReview, "repo:other", ""), "owner", false)
	if err != nil || removed != want {
		t.Fatalf("remove: %+v %v", removed, err)
	}
	if _, err := s.RemoveScope(scopeSet("demo", protocol.ScopeReview, "repo:other", ""), "owner", false); err == nil {
		t.Fatal("second remove accepted")
	}
	left, err := s.NodeScopes("demo")
	if err != nil || len(left) != 0 {
		t.Fatalf("after remove: %+v %v", left, err)
	}
	// Each change is one graph_history row, the history the product reads.
	var history int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM graph_history WHERE type='scope' AND node='demo'`).Scan(&history); err != nil || history != 2 {
		t.Fatalf("graph history rows: %d %v", history, err)
	}
}

func TestScopeGraphUndo(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	scope := scopeSet("demo", protocol.ScopeDeploy, "repo:other", "first")
	if _, err := s.SetScope(scope, "owner", false); err != nil {
		t.Fatal(err)
	}
	scope.Note = "second"
	if _, err := s.SetScope(scope, "owner", false); err != nil {
		t.Fatal(err)
	}
	notes := func() string {
		rows, err := s.NodeScopes("demo")
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Note)
		}
		return strings.Join(out, ",")
	}
	if err := s.GraphUndo(0, "owner"); err != nil || notes() != "first" {
		t.Fatalf("undo note change: %q %v", notes(), err)
	}
	if _, err := s.RemoveScope(scope, "owner", false); err != nil {
		t.Fatal(err)
	}
	if err := s.GraphUndo(0, "owner"); err != nil || notes() != "first" {
		t.Fatalf("undo remove: %q %v", notes(), err)
	}
	var stale int64
	if err := s.db.QueryRow(`SELECT id FROM graph_history WHERE type='scope' AND node='demo' AND new_value LIKE '%second%'`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if err := s.GraphUndo(stale, "owner"); err == nil {
		t.Fatal("stale undo accepted")
	}
}
