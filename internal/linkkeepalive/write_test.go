package linkkeepalive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type heldPeer struct {
	held, release chan struct{}
	pings         atomic.Int32
}

// dialHeldPeer connects to a peer that stops reading in the middle of its first
// message until release closes. The returned channel gets the read error that
// ends the connection.
func dialHeldPeer(t *testing.T) (*heldPeer, *websocket.Conn, <-chan error) {
	t.Helper()
	p := &heldPeer{held: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			OnPingReceived: func(context.Context, []byte) bool { p.pings.Add(1); return false },
		})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(-1)
		_, body, err := ws.Reader(context.Background())
		if err != nil {
			return
		}
		close(p.held)
		select {
		case <-p.release:
		case <-done:
			return
		}
		for err == nil {
			_, _ = io.Copy(io.Discard, body)
			_, body, err = ws.Reader(context.Background())
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) })
	ws, _, err := websocket.Dial(t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	ended := make(chan error, 1)
	go func() {
		_, _, err := ws.Read(context.Background())
		ended <- err
	}()
	return p, ws, ended
}

// Larger than the socket buffers, so a write waits for the peer.
var bigFrame = make([]byte, 16<<20)

func TestNoPongWhileAFrameIsWritten(t *testing.T) {
	t.Parallel()
	p, ws, _ := dialHeldPeer(t)
	m := New()
	wrote := make(chan error, 1)
	go func() { wrote <- m.Write(t.Context(), ws, bigFrame) }()
	<-p.held
	if m.PingReceived() {
		t.Fatal("a pong would queue behind the frame being written")
	}
	close(p.release)
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if !m.PingReceived() {
		t.Fatal("no pong after the write ended")
	}
}

func TestNoPingWhileAFrameIsWritten(t *testing.T) {
	t.Parallel()
	p, ws, ended := dialHeldPeer(t)
	// One message first, so the peer reaches the loop that sees pings.
	if err := ws.Write(t.Context(), websocket.MessageText, []byte("go")); err != nil {
		t.Fatal(err)
	}
	close(p.release)
	m := New()
	m.writing.Store(true)
	// Ends by its own timeout, after many ping ticks.
	m.Run(t.Context(), ws, 5*time.Millisecond, 200*time.Millisecond)
	<-ended
	if n := p.pings.Load(); n != 0 {
		t.Fatalf("sent %d pings during a write", n)
	}
}

func TestWriteLimitNamesItsCause(t *testing.T) {
	t.Parallel()
	_, ws, ended := dialHeldPeer(t)
	m := New()
	m.writeLimit = 100 * time.Millisecond
	if err := m.Write(t.Context(), ws, bigFrame); err == nil {
		t.Fatal("a write the peer never read succeeded")
	}
	got := m.Cause("gateway", <-ended).Error()
	if !strings.Contains(got, "write timeout") {
		t.Fatalf("cause %q does not name the write limit", got)
	}
}

func TestCauseNamesWhatEndedTheLink(t *testing.T) {
	t.Parallel()
	closeFrame := fmt.Errorf("received close frame: %w", websocket.CloseError{Code: websocket.StatusGoingAway})
	for _, tc := range []struct {
		err  error
		want string
	}{
		{closeFrame, "peer closed: the gateway sent a close frame"},
		{io.ErrUnexpectedEOF, "read error"},
		{net.ErrClosed, "closed on this side"},
		{errors.New("failed to write control frame opPong: failed to acquire lock"), "ping timeout: a pong"},
	} {
		got := New().Cause("gateway", tc.err)
		if !strings.HasPrefix(got.Error(), tc.want) || !errors.Is(got, tc.err) {
			t.Errorf("Cause(%v) = %v, want %q and the error kept", tc.err, got, tc.want)
		}
	}
}
