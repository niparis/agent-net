package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/protocol"
)

func waitDaemonLink(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type keepaliveGateway struct {
	pings         atomic.Int32
	respond       atomic.Bool
	traffic       atomic.Bool
	pingTraffic   atomic.Bool
	fragments     atomic.Bool
	fragmentCount atomic.Int32
	accepted      chan *websocket.Conn // when set, gets every link the daemon opens
	// When held is set, a test.big frame stays half read, as at a slow peer,
	// until release closes. got then has its size.
	held, release chan struct{}
	got           chan int
}

func (g *keepaliveGateway) read(ctx context.Context, ws *websocket.Conn) ([]byte, error) {
	_, r, err := ws.Reader(ctx)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReader(r)
	head, _ := br.Peek(40)
	big := g.held != nil && bytes.Contains(head, []byte("test.big"))
	if big {
		g.held <- struct{}{}
		<-g.release
	}
	raw, err := io.ReadAll(br)
	if big && err == nil {
		g.got <- len(raw)
	}
	return raw, err
}

func (g *keepaliveGateway) serve(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OnPingReceived: func(context.Context, []byte) bool {
			g.pings.Add(1)
			return g.respond.Load()
		},
	})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	if g.held != nil {
		ws.SetReadLimit(-1)
	}
	if g.accepted != nil {
		g.accepted <- ws
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		var writer interface{ Write([]byte) (int, error) }
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if g.fragments.Load() {
					if writer == nil {
						w, err := ws.Writer(ctx, websocket.MessageText)
						if err != nil {
							return
						}
						writer = w
					}
					// Non-final frames are buffered by the library. Send enough
					// empty frames to flush the writer on every tick.
					for range 2200 {
						if _, err := writer.Write(nil); err != nil {
							return
						}
					}
					g.fragmentCount.Add(1)
				}
				if g.traffic.Load() && ws.Write(ctx, websocket.MessageText, []byte(`{}`)) != nil {
					return
				}
				if g.pingTraffic.Load() {
					go func() { _ = ws.Ping(ctx) }()
				}
			}
		}
	}()
	for {
		raw, err := g.read(ctx, ws)
		if err != nil {
			return
		}
		var h protocol.Header
		if json.Unmarshal(raw, &h) != nil {
			continue
		}
		var data any = map[string]any{}
		if h.Type == "session.sync" {
			data = map[string]any{"sessions": []any{}}
		}
		b, _ := protocol.EncodeResult(h.ID, data, nil)
		if ws.Write(ctx, websocket.MessageText, b) != nil {
			return
		}
	}
}

func TestLinkKeepaliveDaemonEmptyFragments(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{}
	srv := httptest.NewServer(http.HandlerFunc(peer.serve))
	t.Cleanup(srv.Close)
	// A burst can be hundreds of ms late on a loaded machine, so this link gets
	// a longer timeout, and enough bursts to outlast it.
	d := startLinkDaemon(t, srv.URL, 40*time.Millisecond, 80*time.Millisecond, time.Second)
	first := currentLink(d)
	peer.fragments.Store(true)
	eventually(t, "empty continuation frames", func() bool {
		select {
		case <-first.dead:
			return true
		default:
			return peer.fragmentCount.Load() >= 35
		}
	})
	select {
	case <-first.dead:
		t.Fatalf("link closed after %d empty fragments", peer.fragmentCount.Load())
	default:
	}
	peer.fragments.Store(false)
	eventually(t, "link to close after fragments stop", func() bool {
		select {
		case <-first.dead:
			return true
		default:
			return false
		}
	})
}

func startKeepaliveDaemon(t *testing.T, peer *keepaliveGateway) *Daemon {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(peer.serve))
	t.Cleanup(srv.Close)
	return startLinkDaemon(t, srv.URL, 40*time.Millisecond, 80*time.Millisecond, 300*time.Millisecond)
}

// startLinkDaemon starts a daemon whose gateway is the server at url.
func startLinkDaemon(t *testing.T, url string, backoffMin, backoffMax, keepalive time.Duration) *Daemon {
	t.Helper()
	d, err := New(Config{
		GatewayURL: url, NodeID: "n_test", Token: "test-token", Hostname: "test-host",
		StateDir: seededStateDir(t), SocketPath: filepath.Join(shortDir(t), "d.sock"),
		WorkerCache: t.TempDir(), WorkerTmp: t.TempDir(),
		ClaudeSessionsDir: t.TempDir(), PiSessionsDir: t.TempDir(),
		BackoffMin: backoffMin, BackoffMax: backoffMax,
		KeepalivePingInterval: 40 * time.Millisecond, KeepaliveTimeout: keepalive,
		NoAutoUpgrade: true, DetectHarnesses: func(context.Context) []protocol.HarnessInfo { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	waitDaemonLink(t, "daemon connection", d.Connected)
	return d
}

func currentLink(d *Daemon) *link {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lk
}

func TestLinkKeepaliveDaemonSilentPeerReconnects(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{}
	d := startKeepaliveDaemon(t, peer)
	first := currentLink(d)
	start := time.Now()
	waitDaemonLink(t, "silent gateway link to close", func() bool {
		select {
		case <-first.dead:
			return true
		default:
			return false
		}
	})
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("silent link took %v to close", elapsed)
	}
	if peer.pings.Load() < 2 {
		t.Fatalf("daemon sent only %d pings", peer.pings.Load())
	}
	peer.respond.Store(true)
	waitDaemonLink(t, "daemon redial", func() bool {
		l := currentLink(d)
		return l != nil && l != first
	})
}

func TestLinkKeepaliveDaemonLiveTraffic(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pongs", "data without pongs", "pings without pongs"} {
		t.Run(mode, func(t *testing.T) {
			peer := &keepaliveGateway{}
			peer.respond.Store(mode == "pongs")
			peer.traffic.Store(mode == "data without pongs")
			peer.pingTraffic.Store(mode == "pings without pongs")
			d := startKeepaliveDaemon(t, peer)
			first := currentLink(d)
			waitDaemonLink(t, "many daemon pings", func() bool {
				select {
				case <-first.dead:
					return true
				default:
					return peer.pings.Load() >= 10
				}
			})
			select {
			case <-first.dead:
				t.Fatalf("live link closed after %d pings", peer.pings.Load())
			default:
			}
		})
	}
}

// A dropped link says why it ended. The 2026-11-12 20:32 UTC drop logged only
// "link closed", so a keepalive timeout and a close by the gateway looked the
// same.
func TestLinkCloseCauseNamesKeepaliveTimeout(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{}
	d := startKeepaliveDaemon(t, peer)
	first := currentLink(d)
	waitDaemonLink(t, "silent gateway link to close", func() bool {
		select {
		case <-first.dead:
			return true
		default:
			return false
		}
	})
	if got := first.closeCause(); !strings.Contains(got, "no traffic from the gateway") {
		t.Fatalf("close cause %q does not name the keepalive timeout", got)
	}
}

func TestLinkCloseCauseNamesReadError(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{}
	peer.respond.Store(true)
	peer.traffic.Store(true)
	d := startKeepaliveDaemon(t, peer)
	first := currentLink(d)
	// The gateway answers the daemon's pings and sends data, so the monitor
	// stays quiet. Closing the daemon's own socket ends the read loop with an
	// error that is not a keepalive timeout.
	first.ws.CloseNow()
	waitDaemonLink(t, "link to close", func() bool {
		select {
		case <-first.dead:
			return true
		default:
			return false
		}
	})
	got := first.closeCause()
	if !strings.Contains(got, "closed on this side") || !strings.Contains(got, "use of closed network connection") {
		t.Fatalf("close cause %q does not name the side and carry the read error", got)
	}
}
