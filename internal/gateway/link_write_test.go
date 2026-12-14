package gateway

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

// A request the gateway sends for a caller that gives up must not take the
// node's link with it, and a drop says in the log who ended it.
func TestLinkSurvivesGatewayCallerCancel(t *testing.T) {
	t.Parallel()
	g, logs := loggedGateway(t)
	id, token, err := g.store.CreateNode("test-host", "linux")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	var pings atomic.Int32
	ws := dialLinkPeer(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/node", token, true, &pings)
	waitLink(t, "link registered", func() bool { return nodeConnected(g, id) })
	g.mu.Lock()
	nc := g.conns[id]
	g.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 200 {
		if _, err := nc.call(ctx, "test.gone", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("call with an ended context returned %v", err)
		}
	}
	if err := nc.write(t.Context(), []byte(`{}`)); err != nil {
		t.Fatalf("write after the abandoned calls: %v", err)
	}
	go ws.Close(websocket.StatusNormalClosure, "")
	waitLink(t, "the drop and its cause in the log", func() bool {
		return strings.Contains(logs.String(), "peer closed: the daemon sent a close frame")
	})
}
