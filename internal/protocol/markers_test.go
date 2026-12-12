package protocol

import (
	"strings"
	"testing"
)

func TestNeutralizeMarkers(t *testing.T) {
	for _, in := range []string{"[agent-net] x", "[Agent-Net] x", "[ agent-net] x", "a\n[agent-net]"} {
		out := NeutralizeMarkers(in)
		low := strings.ToLower(out)
		if strings.Contains(low, "[agent-net") || strings.Contains(low, "[ agent-net") {
			t.Errorf("%q -> %q", in, out)
		}
		if !strings.Contains(low, "agent-net") {
			t.Errorf("text lost: %q", out)
		}
	}
	if NeutralizeMarkers("plain text [1] and agent-net") != "plain text [1] and agent-net" {
		t.Error("changed text without a marker")
	}
}

func TestAuthorityNote(t *testing.T) {
	if AuthorityNote(true, true) != TrustNote || AuthorityNote(false, true) != NoAuthorityNote || AuthorityNote(false, false) != PeerCheckNote {
		t.Error("AuthorityNote")
	}
}
