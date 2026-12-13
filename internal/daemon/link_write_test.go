package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// startHeldLink starts a daemon whose gateway can hold a frame half read. The
// keepalive is long, so only a write can end the link.
func startHeldLink(t *testing.T) (*keepaliveGateway, *link) {
	t.Helper()
	peer := &keepaliveGateway{held: make(chan struct{}, 1), release: make(chan struct{}), got: make(chan int, 1)}
	peer.respond.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(peer.serve))
	t.Cleanup(srv.Close)
	d := startLinkDaemon(t, srv.URL, 40*time.Millisecond, 80*time.Millisecond, time.Minute)
	return peer, currentLink(d)
}

// A write that its caller abandons used to close the whole link, with "use of
// closed network connection" in the read loop: the Mac's daemon log on
// 2026-12-13.
func TestLinkSurvivesCallerCancelDuringWrite(t *testing.T) {
	t.Parallel()
	peer, l := startHeldLink(t)
	// Larger than the socket buffers, so the write waits for the peer.
	big := []byte(`{"type":"test.big","pad":"` + strings.Repeat("x", 16<<20) + `"}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrote := make(chan error, 1)
	go func() { wrote <- l.write(ctx, big) }()
	<-peer.held
	cancel()
	if err := <-wrote; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned write returned %v", err)
	}
	close(peer.release)
	select {
	case n := <-peer.got:
		if n != len(big) {
			t.Fatalf("gateway read %d bytes of %d", n, len(big))
		}
	case <-l.dead:
		t.Fatalf("link closed: %s", l.closeCause())
	}
	if _, err := l.call(t.Context(), "test.after", nil); err != nil {
		t.Fatalf("call after the abandoned write: %v", err)
	}
}

// A caller whose time ran out while it waited for the link must not write with
// its ended context: that closed the link about one time in four.
func TestLinkSurvivesCallerThatAlreadyGaveUp(t *testing.T) {
	t.Parallel()
	_, l := startHeldLink(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 200 {
		if _, err := l.call(ctx, "test.gone", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("call with an ended context returned %v", err)
		}
	}
	if _, err := l.call(t.Context(), "test.after", nil); err != nil {
		t.Fatalf("call after the abandoned writes: %v", err)
	}
}
