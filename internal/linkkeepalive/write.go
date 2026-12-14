package linkkeepalive

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Write sends one frame. websocket closes the whole connection when a write's
// context ends while the frame goes out, so ctx only ends the caller's wait: a
// frame that has started still finishes, within the write limit. A nil Monitor
// (a connection a test wired by hand) writes the same way.
func (m *Monitor) Write(ctx context.Context, ws *websocket.Conn, b []byte) error {
	if m == nil {
		m = New()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- m.write(ctx, ws, b) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Monitor) write(ctx context.Context, ws *websocket.Conn, b []byte) error {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	// The caller gave up while it waited for the link: send nothing.
	if err := ctx.Err(); err != nil {
		return err
	}
	m.writing.Store(true)
	defer m.writing.Store(false)
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Not a deadline context: the cause must be on record before the close that
	// the cancel sets off.
	limit := time.AfterFunc(m.writeLimit, func() {
		m.note(fmt.Sprintf("write timeout: a frame was not written within %v", m.writeLimit))
		cancel()
	})
	defer limit.Stop()
	return ws.Write(wctx, websocket.MessageText, b)
}

// PingReceived records a ping and says whether to answer it. A pong waits
// behind the frame being written, and the library closes the connection when
// that takes 5 s. The frame itself already shows the peer this side is alive.
func (m *Monitor) PingReceived() bool {
	m.Received()
	return !m.writing.Load()
}

// ping sends one ping and waits for its pong.
func (m *Monitor) ping(ctx context.Context, ws *websocket.Conn) {
	m.pings.RLock()
	defer m.pings.RUnlock()
	err := ws.Ping(ctx)
	// ctx still runs, so the deadline is the library's own 5 s for writing a
	// control frame. It closes the connection only when the write had started.
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && !strings.Contains(err.Error(), "failed to acquire lock") {
		m.note("ping timeout: a ping was not written within 5 s")
	}
}

// note keeps the first reason this side had to close the connection.
func (m *Monitor) note(cause string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cause == "" {
		m.cause = cause
	}
}

// Cause names why the link ended, for the log. peer names the other end. It
// wraps the read error, so websocket.CloseStatus still sees a close frame.
func (m *Monitor) Cause(peer string, readErr error) error {
	closedHere := errors.Is(readErr, net.ErrClosed)
	if closedHere {
		// A failed ping may still be on its way to note its reason. The
		// connection is closed, so every ping returns at once.
		m.pings.Lock()
		m.pings.Unlock()
	}
	m.mu.Lock()
	cause, timedOut := m.cause, m.timedOut
	m.mu.Unlock()
	switch {
	case timedOut:
		return fmt.Errorf("ping timeout: no traffic from the %s for the keepalive timeout", peer)
	case readErr == nil:
		return errors.New("unknown")
	case cause != "":
	case websocket.CloseStatus(readErr) != -1:
		cause = "peer closed: the " + peer + " sent a close frame"
	case strings.Contains(readErr.Error(), "control frame opPong"):
		cause = "ping timeout: a pong was not written within 5 s"
	case closedHere:
		cause = "closed on this side"
	default:
		cause = "read error"
	}
	return fmt.Errorf("%s: %w", cause, readErr)
}
