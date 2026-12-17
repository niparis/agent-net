package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

// codexRPC is a JSON-RPC connection to the shared Codex app server, over its
// control socket (decision 0012). The socket speaks WebSocket at ws://localhost/
// and has no token: it is a 0600 socket in a 0700 folder.
//
// Discovery only reads and queues on its connection, so it does not keep
// threads loaded. Background start and resume use separate connections that
// stay subscribed until the owner stops them or the daemon shuts down.
type codexRPC struct {
	c    *websocket.Conn
	pid  int // the app server process, from the socket (0 if unknown)
	note func(method string, params json.RawMessage)
	// answer handles a server request. Nil, or a nil result, sends an error.
	// codexNoReply leaves it pending for another subscriber.
	answer func(method string, params json.RawMessage) any

	wmu sync.Mutex // writes

	mu      sync.Mutex
	next    int
	pending map[int]chan codexAnswer

	dead chan struct{}
	once sync.Once
}

// errCodexLinkEnded is the answer of a call whose connection ended under it.
var errCodexLinkEnded = errors.New("the connection to the Codex app server ended")

// codexNoReply lets a subscription keep a thread loaded without competing
// with the owner's approval client for the shared request callback.
type codexNoReply struct{}

// codexSocketPath is the control socket of the shared app server in a Codex
// home folder.
func codexSocketPath(home string) string {
	return filepath.Join(home, "app-server-control", "app-server-control.sock")
}

// codexDaemonDir is where the shared app server really listens: the socket in
// the Codex home is a link into it, as a socket path is limited to about 108
// bytes (decision 0012). A test sets its own.
var codexDaemonDir = "/tmp/codex-daemon-" + strconv.Itoa(os.Getuid())

// codexControlPaths are the paths a worker's sandbox closes: whoever connects
// to the shared app server drives the owner's threads, with their full access
// (decision 0197). They are the folder with the socket in the Codex home, the
// folder it links into, and the link's target when it lies elsewhere. Both
// folders are made where there is a Codex home: bubblewrap cannot close one
// that appears after the worker started, as happens after a reboot.
func codexControlPaths(codexHome string) []string {
	home := resolved(codexHome)
	paths := []string{filepath.Dir(codexSocketPath(home)), codexDaemonDir}
	for i, p := range paths {
		if isDir(home) {
			_ = os.MkdirAll(p, 0o700)
		}
		// The sandbox matches real paths, also of a folder that is not there yet.
		paths[i] = resolved(filepath.Join(resolved(filepath.Dir(p)), filepath.Base(p)))
	}
	if target, err := filepath.EvalSymlinks(codexSocketPath(home)); err == nil && !underAny(target, paths) {
		paths = append(paths, target)
	}
	return paths
}

// dialCodexSocket connects to the control socket and says initialize. The path
// is a symlink to a short path in /tmp (a socket path is limited to about 108
// bytes), so the link is followed first. The target must be a socket of ours.
func dialCodexSocket(ctx context.Context, sock, version string, note func(string, json.RawMessage)) (*codexRPC, error) {
	return dialCodexSocketWithAnswer(ctx, sock, version, note, nil)
}

func dialCodexSocketWithAnswer(ctx context.Context, sock, version string, note func(string, json.RawMessage), answer func(string, json.RawMessage) any) (*codexRPC, error) {
	target, err := filepath.EvalSymlinks(sock)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("%s is not a socket", target)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s is owned by uid %d", target, st.Uid)
	}
	var pidv atomic.Int64
	hc := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, "unix", target)
			if err == nil {
				// The process that listens on the socket is the app server.
				if p, err := peerPID(c); err == nil {
					pidv.Store(int64(p))
				}
			}
			return c, err
		}}}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(dctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, err
	}
	return startCodexRPC(ctx, c, int(pidv.Load()), version, note, answer)
}

// dialCodexWS connects to an app server the daemon started on a loopback
// WebSocket with a capability token, and says initialize. It tries again until
// the server listens or ctx ends; up reports false once the server is gone.
func dialCodexWS(ctx context.Context, addr, token, version string, up func() bool, note func(string, json.RawMessage), answer func(string, json.RawMessage) any) (*codexRPC, error) {
	for {
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		c, _, err := websocket.Dial(dctx, "ws://"+addr, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
		cancel()
		if err == nil {
			return startCodexRPC(ctx, c, 0, version, note, answer)
		}
		if !up() {
			return nil, errCodexExited
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("codex app-server did not accept a connection in time: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// startCodexRPC runs the read loop of a new connection and says initialize.
func startCodexRPC(ctx context.Context, c *websocket.Conn, pid int, version string, note func(string, json.RawMessage), answer func(string, json.RawMessage) any) (*codexRPC, error) {
	c.SetReadLimit(32 << 20)
	r := &codexRPC{c: c, pid: pid, note: note, answer: answer, pending: map[int]chan codexAnswer{}, dead: make(chan struct{})}
	go r.readLoop()
	ictx, icancel := context.WithTimeout(ctx, 10*time.Second)
	defer icancel()
	// Experimental API on: the queue methods are experimental.
	if _, err := r.call(ictx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "agent-net", "title": nil, "version": version},
		"capabilities": map[string]any{"experimentalApi": true}}); err != nil {
		r.close()
		return nil, fmt.Errorf("codex initialize: %w", err)
	}
	if err := r.write(map[string]any{"method": "initialized"}); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

func (r *codexRPC) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.wmu.Lock()
	defer r.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.c.Write(ctx, websocket.MessageText, b)
}

func (r *codexRPC) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ch := make(chan codexAnswer, 1)
	r.mu.Lock()
	r.next++
	id := r.next
	r.pending[id] = ch
	r.mu.Unlock()
	if err := r.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
		// A connection that cannot take a write is over.
		return nil, fmt.Errorf("%w: %v", errCodexLinkEnded, err)
	}
	select {
	case a := <-ch:
		return a.result, a.err
	case <-ctx.Done():
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
		return nil, ctx.Err()
	case <-r.dead:
		return nil, errCodexLinkEnded
	}
}

// isDead says the connection has ended.
func (r *codexRPC) isDead() bool {
	select {
	case <-r.dead:
		return true
	default:
		return false
	}
}

func (r *codexRPC) close() {
	r.once.Do(func() { close(r.dead) })
	r.c.Close(websocket.StatusNormalClosure, "")
}

func (r *codexRPC) readLoop() {
	defer r.once.Do(func() { close(r.dead) })
	for {
		_, data, err := r.c.Read(context.Background())
		if err != nil {
			return
		}
		var m codexMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			// Retained owner subscriptions leave requests for the owner. Other
			// clients keep their existing answer or MethodNotFound behavior.
			var result any
			if r.answer != nil {
				result = r.answer(m.Method, m.Params)
			}
			if _, silent := result.(codexNoReply); silent {
				continue
			}
			if result != nil {
				r.write(map[string]any{"id": m.ID, "result": result})
				continue
			}
			r.write(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "agent-net does not answer " + m.Method}})
		case m.Method != "":
			if r.note != nil {
				r.note(m.Method, m.Params)
			}
		case len(m.ID) > 0:
			var id int
			if json.Unmarshal(m.ID, &id) != nil {
				continue
			}
			r.mu.Lock()
			ch := r.pending[id]
			delete(r.pending, id)
			r.mu.Unlock()
			if ch == nil {
				continue
			}
			if m.Error != nil {
				ch <- codexAnswer{err: errors.New(m.Error.Message)}
			} else {
				ch <- codexAnswer{result: m.Result}
			}
		}
	}
}
