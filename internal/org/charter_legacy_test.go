package org

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func insertLegacyCharterRow(t *testing.T, s *Store, level, scope, attr, value string) {
	t.Helper()
	_, err := s.db.Exec(
		`INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES(?,?,?,?,1,'owner')`,
		level, scope, attr, value,
	)
	must(t, err)
}

func legacyCharterAttrCount(t *testing.T, s *Store, level, scope string) int {
	t.Helper()
	var n int
	must(t, s.db.QueryRow(
		`SELECT COUNT(*) FROM charter_values WHERE level=? AND scope=? AND attr IN ('accepts','refuses','rules')`,
		level, scope,
	).Scan(&n))
	return n
}

func TestLegacyCharterRowsReadWithoutDataLoss(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	insertProject(t, s, "legacy-only")
	insertAgent(t, s, "worker1", "worker")

	insertLegacyCharterRow(t, s, "repo", "alpha", "purpose", "Sells things.")
	insertLegacyCharterRow(t, s, "repo", "alpha", "accepts", "bug fixes")
	insertLegacyCharterRow(t, s, "repo", "alpha", "refuses", "secrets")
	insertLegacyCharterRow(t, s, "repo", "alpha", "rules", "keep PRs small")

	insertLegacyCharterRow(t, s, "repo", "legacy-only", "accepts", "docs")
	insertLegacyCharterRow(t, s, "repo", "legacy-only", "refuses", "deploys")

	insertLegacyCharterRow(t, s, "agent", "worker1", "purpose", "Reviews changes.")
	insertLegacyCharterRow(t, s, "agent", "worker1", "refuses", "force push")

	repoOnly, err := s.EffectiveCharter("alpha", "")
	must(t, err)
	wantRepo := "Sells things.\nAccepts: bug fixes\nRefuses: secrets\nRules: keep PRs small"
	if repoOnly.Purpose != wantRepo {
		t.Fatalf("repo purpose = %q, want %q", repoOnly.Purpose, wantRepo)
	}

	legacyOnly, err := s.EffectiveCharter("legacy-only", "")
	must(t, err)
	wantLegacy := "Accepts: docs\nRefuses: deploys"
	if legacyOnly.Purpose != wantLegacy {
		t.Fatalf("legacy-only purpose = %q, want %q", legacyOnly.Purpose, wantLegacy)
	}

	combined, err := s.EffectiveCharter("alpha", "worker1")
	must(t, err)
	wantCombined := wantRepo + "\nReviews changes.\nRefuses: force push"
	if combined.Purpose != wantCombined {
		t.Fatalf("combined purpose = %q, want %q", combined.Purpose, wantCombined)
	}
}

func TestWritingPurposeClearsLegacyCharterRows(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	must(t, s.EnableGraphRefs())
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "alpha"}, "owner", false))
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "beta"}, "owner", false))
	must(t, s.GraphLifecycle("agent.create", protocol.GraphLifecycleRequest{Name: "worker1"}, "owner", false))

	insertLegacyCharterRow(t, s, "repo", "alpha", "purpose", "Old purpose.")
	insertLegacyCharterRow(t, s, "repo", "alpha", "accepts", "bug fixes")
	insertLegacyCharterRow(t, s, "repo", "alpha", "refuses", "secrets")
	insertLegacyCharterRow(t, s, "repo", "alpha", "rules", "keep short")
	insertLegacyCharterRow(t, s, "repo", "beta", "accepts", "stay intact")
	insertLegacyCharterRow(t, s, "agent", "worker1", "accepts", "reviews")
	insertLegacyCharterRow(t, s, "agent", "worker1", "refuses", "force push")

	// Updating purpose replaces legacy rows on repo alpha only.
	must(t, s.SetCharter("alpha", "purpose", "Flat repo purpose.", "owner"))
	if n := legacyCharterAttrCount(t, s, "repo", "alpha"); n != 0 {
		t.Fatalf("repo alpha legacy rows after write = %d, want 0", n)
	}
	if n := legacyCharterAttrCount(t, s, "repo", "beta"); n != 1 {
		t.Fatalf("repo beta legacy rows = %d, want 1 (untouched)", n)
	}
	got, err := s.EffectiveCharter("alpha", "")
	must(t, err)
	if got.Purpose != "Flat repo purpose." {
		t.Fatalf("repo alpha purpose = %q, want %q", got.Purpose, "Flat repo purpose.")
	}

	// Clearing purpose on an agent that only had legacy rows still deletes them.
	must(t, s.SetRefCharter(protocol.GraphRef{Kind: "agent", ID: "worker1"}, "purpose", "", "owner", false))
	if n := legacyCharterAttrCount(t, s, "agent", "worker1"); n != 0 {
		t.Fatalf("agent worker1 legacy rows after clear = %d, want 0", n)
	}
	gotAgent, err := s.EffectiveCharter("", "worker1")
	must(t, err)
	if gotAgent.Purpose != "" {
		t.Fatalf("agent worker1 purpose = %q, want empty", gotAgent.Purpose)
	}
}
