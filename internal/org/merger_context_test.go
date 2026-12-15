package org

import (
	"strings"
	"testing"
)

func TestMergerContextContainsBrief(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertAgent(t, s, "merge-agent", "merger")
	insertAgent(t, s, "member-agent", "")
	addRepo(t, s, "demo", "", "pinned")
	for _, x := range []struct {
		id, agent string
		merger    bool
	}{{"role", "merge-agent", true}, {"pinned", "member-agent", true}, {"member", "member-agent", false}} {
		addSession(t, s, x.id, "codex", x.agent, "demo", "", true, 0)
		text, err := s.ContextText(x.id)
		must(t, err)
		if got := strings.Contains(text, "You are this project's merger."); got != x.merger {
			t.Errorf("%s brief present=%v, want %v: %s", x.id, got, x.merger, text)
		}
	}
}
