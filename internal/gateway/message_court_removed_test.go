package gateway

import (
	"strings"
	"testing"
)

func TestMessageCourtOperationsRemoved(t *testing.T) {
	s, _ := newTestStore(t)
	g := &Gateway{store: s}
	for _, op := range []string{"held.list", "held.answer", "outcome.resolve", "query.outcome_inbox"} {
		_, err := g.handle(t.Context(), &nodeConn{}, op, []byte(`{}`))
		if err == nil || !strings.Contains(err.Error(), "unknown frame type") {
			t.Errorf("%s: got %v, want unknown frame type", op, err)
		}
	}
}
