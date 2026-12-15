package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
	"testing"
)

func newCTOStateTestDaemon(t *testing.T, onCall func(*Daemon)) *Daemon {
	t.Helper()
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	d := &Daemon{st: st, log: log.New(io.Discard, "", 0)}
	d.cfg.testGatewayCall = func(_ context.Context, _ string, _ any) (json.RawMessage, bool, error) {
		onCall(d)
		return json.RawMessage(`{"id":7}`), true, nil
	}
	return d
}

func TestCodexCTONewNeedsNoGatewayCall(t *testing.T) {
	called := false
	d := newCTOStateTestDaemon(t, func(*Daemon) { called = true })
	if _, err := d.codexCTONew(context.Background()); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("new CTO conversation called the gateway")
	}
}

func TestClaudeCTONewNeedsNoGatewayCall(t *testing.T) {
	called := false
	d := newCTOStateTestDaemon(t, func(*Daemon) { called = true })
	if _, err := (claudeCTOHarness{}).newConversation(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("new CTO conversation called the gateway")
	}
}

func TestCTOEventsHaveNoGraphCursor(t *testing.T) {
	data, err := json.Marshal(protocol.CTOEvents{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"graph_after"`) {
		t.Fatalf("events retain graph cursor: %s", data)
	}
}
