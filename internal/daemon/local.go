package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// localServer serves the JSON-lines socket used by `agent-net mcp`, the Pi
// extension and the CLI.
type localServer struct {
	d    *Daemon
	path string // the public path, a symlink to real
	real string // the socket file in socketDir

	// bindMu serializes restore and close, the two steps that change the socket
	// files. It guards ln, id and closed.
	bindMu sync.Mutex
	ln     *net.UnixListener // listens on real
	id     fileID            // the socket file ln made
	closed bool
	// problem is the last restore error that was logged. Only checkSocket uses it.
	problem string

	mu    sync.Mutex
	conns map[*localConn]bool
}

// listenLocal listens on path, with the socket itself in socketDir(path) and a
// symlink at path. A sandbox can bind the folder, so its worker reaches the
// socket a later daemon creates at the same path.
func listenLocal(d *Daemon, path string) (*localServer, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Tighten a directory we own. A shared one such as /tmp stays as it is;
	// the socket itself is 0600.
	os.Chmod(dir, 0o700)
	if _, err := os.Lstat(path); err == nil {
		if socketLive(path) {
			return nil, fmt.Errorf("another daemon is already listening on %s", path)
		}
		os.Remove(path)
	}
	real := socketFile(path)
	if err := os.MkdirAll(socketDir(path), 0o700); err != nil {
		return nil, err
	}
	os.Chmod(socketDir(path), 0o700)
	if _, err := os.Lstat(real); err == nil {
		if socketLive(real) {
			return nil, fmt.Errorf("another daemon is already listening on %s", real)
		}
		os.Remove(real)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: real, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(real, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	id, err := statFileID(real)
	if err != nil {
		ln.Close()
		return nil, err
	}
	if err := os.Symlink(linkTarget(real), path); err != nil {
		ln.Close()
		os.Remove(real)
		return nil, err
	}
	return &localServer{d: d, ln: ln, id: id, path: path, real: real, conns: map[*localConn]bool{}}, nil
}

// socketCheckEvery is how often the daemon checks that its socket is still at
// its path. A check is two stats and a readlink, so the cost is small, and a
// socket that a cleaner removed is back within this time.
const socketCheckEvery = 2 * time.Second

// serve accepts clients and checks the socket every socketCheckEvery, until ctx
// ends.
func (s *localServer) serve(ctx context.Context) {
	s.acceptFrom(ctx, s.ln)
	t := time.NewTicker(socketCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.checkSocket(ctx)
		}
	}
}

// acceptFrom serves the clients that connect to ln, until ln is closed.
func (s *localServer) acceptFrom(ctx context.Context, ln *net.UnixListener) {
	s.d.wg.Add(1)
	go func() {
		defer s.d.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			lc := &localConn{d: s.d, c: c, srv: s, acks: map[string]chan ack{}, closed: make(chan struct{}), replied: make(chan struct{})}
			s.mu.Lock()
			s.conns[lc] = true
			s.mu.Unlock()
			s.d.wg.Add(1)
			go func() {
				defer s.d.wg.Done()
				lc.run(ctx)
			}()
		}
	}()
}

// checkSocket puts the socket back when its file or its public link is gone or
// is not the one this daemon made. A problem it cannot fix is logged once, not
// on every check.
func (s *localServer) checkSocket(ctx context.Context) {
	report, err := s.restore(ctx, s.probe())
	if report != "" {
		s.d.Logf("%s", report)
	}
	if err == nil {
		s.problem = ""
		return
	}
	if msg := err.Error(); msg != s.problem {
		s.problem = msg
		s.d.Logf("daemon socket %s cannot be restored: %v", s.path, err)
	}
}

// liveness says whether a socket that accepts clients sits at one of the two
// paths and is not this daemon's.
type liveness struct{ file, link bool }

// probe finds the liveness that restore needs. It dials, which reaches another
// process, so it runs before bindMu is taken. It dials only where the path holds
// a file this daemon did not make, so a healthy check makes no connection.
func (s *localServer) probe() liveness {
	s.bindMu.Lock()
	id := s.id
	s.bindMu.Unlock()
	var l liveness
	if got, err := statFileID(s.real); err == nil && got != id {
		l.file = socketLive(s.real)
	}
	if fi, err := os.Lstat(s.path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		l.link = socketLive(s.path)
	}
	return l
}

// restore returns the log line for what it changed, or "" when the socket and
// its link are in place. Clients already connected are not touched: their
// connections do not depend on the socket file. l comes from probe.
func (s *localServer) restore(ctx context.Context, l liveness) (string, error) {
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	if s.closed {
		return "", nil
	}
	id, err := statFileID(s.real)
	fileOK := err == nil && id == s.id
	linkOK := linkPointsTo(s.path, linkTarget(s.real))
	if fileOK && linkOK {
		return "", nil
	}
	if err := os.MkdirAll(socketDir(s.path), 0o700); err != nil {
		return "", err
	}
	os.Chmod(socketDir(s.path), 0o700)
	report := ""
	if !fileOK {
		if err := s.listenAgain(ctx, l.file); err != nil {
			return "", err
		}
		report = fmt.Sprintf("daemon socket %s was removed; listening again", s.path)
	}
	if !linkOK {
		if err := s.relink(l.link); err != nil {
			return report, err
		}
		if report == "" {
			report = fmt.Sprintf("daemon socket link %s was removed; linked again", s.path)
		}
	}
	return report, nil
}

// listenAgain listens on a new socket file at s.real and stops the old
// listener. A socket that another daemon listens on (live) is not taken.
func (s *localServer) listenAgain(ctx context.Context, live bool) error {
	if _, err := os.Lstat(s.real); err == nil {
		if live {
			return fmt.Errorf("another daemon is listening on %s", s.real)
		}
		if err := os.Remove(s.real); err != nil {
			return err
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.real, Net: "unix"})
	if err != nil {
		return err
	}
	if err := os.Chmod(s.real, 0o600); err != nil {
		ln.Close()
		return err
	}
	id, err := statFileID(s.real)
	if err != nil {
		ln.Close()
		return err
	}
	// The old listener must not remove the file: its path now holds the new socket.
	s.ln.SetUnlinkOnClose(false)
	s.ln.Close()
	s.ln, s.id = ln, id
	s.acceptFrom(ctx, ln)
	return nil
}

// relink points the public path at the socket file. A file there that is
// neither a link nor a socket is not the daemon's, so it is left alone.
func (s *localServer) relink(live bool) error {
	if fi, err := os.Lstat(s.path); err == nil {
		if fi.Mode()&(os.ModeSymlink|os.ModeSocket) == 0 {
			return fmt.Errorf("%s is neither a link nor a socket", s.path)
		}
		if fi.Mode()&os.ModeSocket != 0 && live {
			return fmt.Errorf("another daemon is listening on %s", s.path)
		}
		if err := os.Remove(s.path); err != nil {
			return err
		}
	}
	return os.Symlink(linkTarget(s.real), s.path)
}

func (s *localServer) close() {
	s.bindMu.Lock()
	if s.closed {
		s.bindMu.Unlock()
		return
	}
	s.closed = true
	// Remove only the files that are still this daemon's. Another daemon may
	// have put its own socket at the same path.
	s.ln.SetUnlinkOnClose(false)
	s.ln.Close()
	if id, err := statFileID(s.real); err == nil && id == s.id {
		os.Remove(s.real)
	}
	if linkPointsTo(s.path, linkTarget(s.real)) {
		os.Remove(s.path)
	}
	s.bindMu.Unlock()
	s.mu.Lock()
	for lc := range s.conns {
		lc.close()
	}
	s.mu.Unlock()
}

// fileID names a file by device and inode. The daemon keeps the ID of the socket
// file it made, to tell that file from another one at the same path.
type fileID struct{ dev, ino uint64 }

func statFileID(path string) (fileID, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return fileID{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, fmt.Errorf("no inode number for %s", path)
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, nil
}

// socketLive reports whether something accepts connections on the socket at path.
func socketLive(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// linkTarget is what the public link points at: the socket file, by a path
// relative to the link. The relative path keeps working when the folder moves,
// and the link is not followed by the sandbox's folder bind.
func linkTarget(real string) string {
	return filepath.Join(filepath.Base(filepath.Dir(real)), filepath.Base(real))
}

// linkPointsTo reports whether path is a link to target.
func linkPointsTo(path, target string) bool {
	got, err := os.Readlink(path)
	return err == nil && got == target
}

type ack struct {
	ok     bool
	detail string
}

type localConn struct {
	d   *Daemon
	c   net.Conn
	srv *localServer

	wmu    sync.Mutex
	once   sync.Once
	closed chan struct{}
	// replied closes once the connection's first request, its hello, has its
	// reply written. A newer hello closes this connection only after that.
	replied chan struct{}

	mu     sync.Mutex
	client string

	ls    *localSession // bound session; nil for cli
	ended bool          // plugin reported an explicit session shutdown
	acks  map[string]chan ack
	// peerPID is the process ID of the other end, read in hello.
	peerPID     int
	agyNativeID string        // untrusted until session discovery verifies it
	mcpLinked   *localSession // the Claude session this MCP connection counts for (upgrade.go)
	tui         bool          // an owner-gated TUI subscribed to interface pushes
	cto         bool          // private CTO process-tree gate
	// ctoCodex marks a cto-mcp channel of a Codex thread. Its peer check is
	// the thread it named, ctoThread; "" is unbound.
	ctoCodex  bool
	ctoThread string
	// tx holds the session_text requests sent to this plugin (sessiontext.go).
	tx textState
}

// isClosed reports whether close was called. A nil connection is not closed.
func (lc *localConn) isClosed() bool {
	if lc == nil {
		return false
	}
	select {
	case <-lc.closed:
		return true
	default:
		return false
	}
}

func (lc *localConn) close() {
	lc.once.Do(func() {
		close(lc.closed)
		lc.c.Close()
	})
}

// closeAfterHello closes a connection that a newer hello for its session has
// replaced. That connection's own hello may still be waiting for the gateway,
// and its reply must reach the client before the socket closes.
func (lc *localConn) closeAfterHello() {
	select {
	case <-lc.replied:
		lc.close()
		return
	default:
	}
	go func() {
		select {
		case <-lc.replied:
		case <-lc.closed:
		}
		lc.close()
	}()
}

func (lc *localConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return lc.writeLine(b)
}

// writeLine sends one encoded JSON line on the connection.
func (lc *localConn) writeLine(b []byte) error {
	lc.wmu.Lock()
	defer lc.wmu.Unlock()
	lc.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := lc.c.Write(append(b, '\n'))
	return err
}

// push sends a message to a plugin and waits for its confirmation.
func (lc *localConn) push(ctx context.Context, m protocol.Message, timeout time.Duration) Result {
	return lc.pushWithConfirmation(ctx, m, timeout, false)
}

func (lc *localConn) pushWithConfirmation(ctx context.Context, m protocol.Message, timeout time.Duration, required bool) Result {
	ch := make(chan ack, 1)
	lc.mu.Lock()
	lc.acks[m.ID] = ch
	lc.mu.Unlock()
	defer func() {
		lc.mu.Lock()
		delete(lc.acks, m.ID)
		lc.mu.Unlock()
	}()
	if err := lc.writeJSON(map[string]any{"method": "deliver", "params": map[string]any{"message": m}}); err != nil {
		return Result{Uncertain: true, Detail: "write failed after connecting; the message may have arrived: " + err.Error()}
	}
	select {
	case a := <-ch:
		if a.ok {
			if required && a.detail != "pi worker turn started" {
				return Result{Uncertain: true, Detail: "Pi extension did not confirm the worker turn; the message may have arrived; update the extension"}
			}
			return Result{Delivered: true, Detail: a.detail}
		}
		return Result{Detail: "plugin refused: " + a.detail}
	case <-time.After(timeout):
		if required {
			return Result{Uncertain: true, Detail: "plugin did not confirm the worker turn; the message may have arrived"}
		}
		return Result{Uncertain: true, Detail: "plugin did not confirm delivery; the message may have arrived"}
	case <-lc.closed:
		return Result{Uncertain: true, Detail: "plugin connection closed before confirmation; the message may have arrived"}
	case <-ctx.Done():
		return Result{Uncertain: true, Detail: "delivery canceled before confirmation; the message may have arrived"}
	}
}

// answersDuringAdoption names the command line calls that need nothing of the
// workers of the last run. Every other one waits until they are taken back.
var answersDuringAdoption = map[string]bool{"info": true, "session_text": true}

// waitAdopted waits until the workers of the last run are taken back. It reports
// false when ctx ends first.
func (d *Daemon) waitAdopted(ctx context.Context) bool {
	if d.adopted == nil {
		return true
	}
	select {
	case <-d.adopted:
		return true
	case <-ctx.Done():
		return false
	}
}

// waitAdoptedTimed is waitAdopted, with the wait in the call's slow log line
// when there was one.
func (d *Daemon) waitAdoptedTimed(ctx context.Context, ph *callPhases) bool {
	if d.adopted != nil {
		select {
		case <-d.adopted:
		default:
			defer ph.begin("adopt")()
		}
	}
	return d.waitAdopted(ctx)
}

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (lc *localConn) respond(id json.RawMessage, result any, err error) {
	// Hook delivery is confirmed by the response write, not its construction.
	hookReply, _ := result.(*agyHookReply)
	if hookReply != nil {
		result = hookReply.value
	}
	m := map[string]any{}
	if len(id) > 0 {
		m["id"] = id
	}
	if err != nil {
		m["error"] = err.Error()
	} else {
		if result == nil {
			result = map[string]any{}
		}
		m["result"] = result
	}
	writeErr := lc.writeReply(m)
	if hookReply != nil {
		hookReply.confirm(writeErr)
	}
}

func (lc *localConn) run(ctx context.Context) {
	defer lc.cleanup()
	sc := bufio.NewScanner(lc.c)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20) // a plugin may answer session_text with a few hundred KB
	first := true
	for sc.Scan() {
		var req request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			lc.respond(nil, nil, errors.New("bad JSON"))
			return
		}
		if first {
			first = false
			if req.Method != "hello" {
				lc.respond(req.ID, nil, errors.New("the first request must be hello"))
				return
			}
			res, err := lc.hello(req.Params)
			lc.respond(req.ID, res, err)
			close(lc.replied)
			lc.logHelloRefusal(req.Params, err)
			if err != nil {
				return
			}
			continue
		}
		if req.Method == "delivered" {
			lc.respond(req.ID, lc.delivered(req.Params), nil)
			continue
		}
		if req.Method == "session_text_result" {
			lc.textResult(req.Params)
			lc.respond(req.ID, nil, nil)
			continue
		}
		lc.d.wg.Add(1)
		go func() {
			defer lc.d.wg.Done()
			timeout := 40 * time.Second
			if strings.HasPrefix(req.Method, "mcp_") {
				timeout = protocol.MCPMaxTimeout + time.Minute // a tool call may run as long as its server allows
			}
			if req.Method == "send" || req.Method == "owner_send" {
				timeout = 100 * time.Second
			}
			if req.Method == "file_send" {
				timeout = 90*time.Second + protocol.MaxFilesPerMessage*fileTaildropTimeout
			}
			if req.Method == protocol.OpWorkerStart {
				timeout = lc.d.workerSettings("").StartTimeout + 60*time.Second // the machine starts a harness
			}
			cctx, cancel := context.WithTimeout(withVia(ctx, lc.via()), timeout)
			defer cancel()
			lc.mu.Lock()
			operator := lc.client == "cli"
			lc.mu.Unlock()
			started := time.Now()
			ph := &callPhases{}
			cctx = context.WithValue(cctx, phasesKey{}, ph)
			var res any
			var err error
			adopted := true
			if operator && !answersDuringAdoption[req.Method] {
				adopted = lc.d.waitAdoptedTimed(cctx, ph)
			}
			if !adopted {
				err = errors.New("the daemon is still starting; try again")
			} else if operator && cacheOperatorRead(req.Method) {
				// Check each caller, including cache hits, before sharing owner data.
				if operatorMethods[req.Method] || req.Method == protocol.OpWorkerProfiles {
					gated := ph.begin("gate")
					err = lc.operatorGate(req.Method)
					gated()
				}
				if err == nil {
					cacheMethod := req.Method
					lc.mu.Lock()
					if req.Method == "list" && lc.tui {
						cacheMethod += ":tui"
					}
					lc.mu.Unlock()
					read := ph.begin("read")
					res, err = lc.d.operatorReads.do(cctx, cacheMethod, req.Params, func(ctx context.Context) (any, error) {
						if operatorMethods[req.Method] {
							value, _, err := lc.dispatchOwner(ctx, req.Method, req.Params)
							return value, err
						}
						return lc.dispatch(ctx, req.Method, req.Params)
					})
					read()
				}
			} else {
				res, err = lc.dispatch(cctx, req.Method, req.Params)
			}
			if operator {
				lc.d.logSlowOperatorCall(req.Method, started, ph)
			}
			lc.respond(req.ID, res, err)
		}()
	}
}

func (lc *localConn) cleanup() {
	// Closed first: a slot request still being served sees it and takes
	// nothing after the release below.
	lc.close()
	lc.d.releaseTestSlot(lc)
	lc.d.topics.remove(lc)
	lc.srv.mu.Lock()
	delete(lc.srv.conns, lc)
	lc.srv.mu.Unlock()
	lc.unlinkMCP()
	lc.mu.Lock()
	ls, ended := lc.ls, lc.ended
	lc.mu.Unlock()
	if ls == nil || ls.conn != lc {
		return
	}
	d := lc.d
	k := key(ls.info.Harness, ls.info.NativeID)
	d.mu.Lock()
	if d.sessions[k] != ls {
		d.mu.Unlock()
		return
	}
	delete(d.sessions, k)
	ls.lossOwned = true
	rm := protocol.SessionRemove{
		SessionID: ls.sessionID,
		Lost:      !ended && !ls.ownerStopped && ls.info.Worker == nil && ls.info.Status == "busy",
		Gone:      !ended && !ls.ownerStopped && ls.info.Worker == nil && protocol.WakeHarness(ls.info.Harness),
	}
	d.mu.Unlock()
	if !d.goBackground(func() { d.removeAfterUpsert(ls, k, rm, true) }) {
		d.mu.Lock()
		ls.lossOwned = false
		d.mu.Unlock()
	}
}

func (lc *localConn) delivered(raw json.RawMessage) any {
	var p struct {
		MessageID string `json:"message_id"`
		OK        bool   `json:"ok"`
		Detail    string `json:"detail"`
	}
	json.Unmarshal(raw, &p)
	lc.mu.Lock()
	ch := lc.acks[p.MessageID]
	lc.mu.Unlock()
	if ch != nil {
		select {
		case ch <- ack{p.OK, p.Detail}:
		default:
		}
	}
	return nil
}

type helloParams struct {
	OpenCodeActivity int64  `json:"opencode_activity"`
	Client           string `json:"client"`
	Via              string `json:"via"`
	TUI              bool   `json:"tui"`
	Harness          string `json:"harness"`
	NativeID         string `json:"native_id"`
	Cwd              string `json:"cwd"`
	Status           string `json:"status"`
	// Mode and Model are optional. A plugin says whether a person has the
	// session open (foreground, background or unknown) and which model it runs.
	Mode  string `json:"mode"`
	Model string `json:"model"`
	// ContextTokens and ContextLimit are the harness's estimate of the current
	// context and the model window. Pi reports both; other plugins may omit them.
	ContextTokens int64 `json:"context_tokens"`
	ContextLimit  int64 `json:"context_limit"`
	// Name is optional. It is the name (title) the harness gives the session,
	// shown in the TASK column until the agent announces a task; it is not the
	// session's network name, which the gateway takes from the project.
	Name string `json:"name"`
	// StartRef is the AGENT_NET_START_ID or AGENT_NET_SESSION inherited by the
	// MCP process from the daemon launch that started this session.
	StartRef string `json:"start_ref"`
	// Protocol is the local protocol version of the client; Version is its
	// agent-net version (for the error message). Old clients send neither.
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
}

func (lc *localConn) hello(raw json.RawMessage) (any, error) {
	var p helloParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("bad hello params")
	}
	d := lc.d
	if err := d.checkClientProtocol(p.Protocol, p.Version); err != nil {
		return nil, err
	}
	// The socket opens before the workers of the last run are taken back.
	// A worker's own plugin can say hello in that gap, and it must find its
	// worker. The command line is answered at once; its calls wait in run.
	if d.adopted != nil && p.Client != "cli" {
		select {
		case <-d.adopted:
		case <-time.After(30 * time.Second):
		}
	}
	pid, err := peerPID(lc.c)
	if err != nil {
		return nil, fmt.Errorf("cannot read the peer process: %w", err)
	}
	switch p.Client {
	case "cto-mcp":
		if p.Harness == "codex" {
			return lc.helloCTOCodex(p, pid)
		}
		claimedByRef := false
		if p.StartRef != "" {
			outcome, reason := d.noteClaudeMCPStart(p.StartRef, p.NativeID, p.Cwd, pid, true)
			if outcome == claudeClaimSkipped && (reason == "wrong_folder" || reason == "wrong_client" || reason == "missing_session_id") {
				return nil, fmt.Errorf("CTO start_ref refused: %s", reason)
			}
			claimedByRef = outcome == claudeClaimClaimed
		}
		if !claimedByRef {
			// Claude may start its MCP child before --bg returns its session id.
			// Wait for the start to finish.
			deadline := time.NewTimer(15 * time.Second)
			defer deadline.Stop()
			for !d.isCTOPeer(pid) && d.claudeCTOStarting.Load() {
				select {
				case <-deadline.C:
					return nil, errors.New("CTO session startup timed out")
				case <-time.After(25 * time.Millisecond):
				}
			}
			if !d.isCTOPeer(pid) {
				return nil, errors.New("only the CTO server's process tree can use this channel")
			}
		}
		lc.mu.Lock()
		lc.client, lc.peerPID = "cto-mcp", pid
		lc.mu.Unlock()
		return map[string]any{"version": d.helloVersion(), "protocol": protocol.LocalProtocol}, nil

	case "cli":
		lc.mu.Lock()
		lc.client = "cli"
		lc.peerPID = pid
		lc.mu.Unlock()
		if p.TUI {
			if err := lc.operatorGate("tui"); err != nil {
				return nil, err
			}
			lc.mu.Lock()
			lc.tui = true
			lc.mu.Unlock()
		}
		return map[string]any{"node_id": d.cfg.NodeID, "version": d.helloVersion(), "protocol": protocol.LocalProtocol}, nil

	case "mcp":
		if p.Harness == "agy" {
			if w := d.workerForPeer(pid); w != nil && w.harness == "agy" {
				return lc.helloAgyMCP(p, pid)
			}
			if p.NativeID != "" && d.agyWorkerConversation(p.NativeID) {
				return nil, errors.New("peer check failed: that conversation belongs to an Antigravity worker")
			}
			return lc.helloInteractiveAgy(p, pid)
		}
		if p.Harness == "codex" {
			return lc.helloCodexMCP(p, pid)
		}
		if p.Harness != "claude" || p.NativeID == "" {
			return nil, errors.New("mcp clients must say harness claude and a native_id")
		}
		claimedByRef := false
		if p.StartRef != "" {
			outcome, reason := d.noteClaudeMCPStart(p.StartRef, p.NativeID, p.Cwd, pid, false)
			if outcome == claudeClaimSkipped && (reason == "wrong_folder" || reason == "wrong_client" || reason == "missing_session_id") {
				return nil, fmt.Errorf("claude start_ref refused: %s", reason)
			}
			claimedByRef = outcome == claudeClaimClaimed
		}
		if !claimedByRef {
			ppid, err := parentPID(pid)
			if err != nil {
				return nil, fmt.Errorf("cannot read the parent process: %w", err)
			}
			raw, err := os.ReadFile(filepath.Join(d.cfg.ClaudeSessionsDir, strconv.Itoa(ppid)+".json"))
			if err != nil {
				return nil, fmt.Errorf("peer check failed: parent process %d is not a Claude Code session", ppid)
			}
			var sf struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(raw, &sf) != nil || sf.SessionID != p.NativeID {
				return nil, errors.New("peer check failed: native_id does not match the Claude session of the parent process")
			}
		}
		var ls *localSession
		deadline := time.Now().Add(d.cfg.ClaudeDiscoveryGrace)
		for {
			d.mu.Lock()
			ls = d.sessions[key("claude", p.NativeID)]
			d.mu.Unlock()
			if ls != nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if ls == nil {
			return nil, errors.New("the daemon has not discovered this Claude session")
		}
		lc.bind("mcp", ls)
		lc.linkMCP(ls)
		d.noteMCPHello(p.NativeID)
		// One line per hello. After an upgrade, a session's `agent-net mcp` says
		// hello on the old version (and is told to switch), then on the new one.
		ver := p.Version
		if ver == "" {
			ver = "(unknown version)"
		}
		d.Logf("mcp hello: claude session %s pid %d runs agent-net %s, daemon runs %s", p.NativeID, pid, ver, d.helloVersion())
		return d.mcpHelloResult(ls, "claude", p.Version), nil

	case "pi", "opencode":
		// Plugin clients run inside the harness process. The OpenCode plugin
		// opens one connection per session, all from the one service process.
		if p.Harness != p.Client || p.NativeID == "" {
			return nil, fmt.Errorf("%s clients must say harness %s and a native_id", p.Client, p.Client)
		}
		if err := d.checkPluginPeer(p.Client, pid); err != nil {
			return nil, err
		}
		status := p.Status
		if status == "" {
			status = "idle"
		}
		if !validStatus(status) {
			return nil, fmt.Errorf("bad status %q", status)
		}
		if p.Mode != "" && !protocol.ValidMode(p.Mode) {
			return nil, fmt.Errorf("bad mode %q", p.Mode)
		}
		// A worker's own harness process connects as its session, and nobody
		// else may: the user's service sees the worker's sessions in the shared
		// database and would try to register them too.
		var wk *worker
		var winfo *protocol.WorkerInfo
		if wk = d.workerForPeer(pid); wk != nil {
			if err := d.bindWorkerNative(wk, p.NativeID); err != nil {
				return nil, err
			}
			winfo = d.workerInfo(wk)
			p.Mode = protocol.ModeBackground // nobody watches a worker
		} else if d.workerOwnsNative(p.Client, p.NativeID) || d.st.workerNativeKnown(p.Client, p.NativeID) {
			return nil, errors.New("that session belongs to a worker started by this daemon; only the worker's own process can connect as it")
		} else if d.inWorktreesDir(p.Cwd) {
			// A worker of an older run, whose record is gone: the native ID is
			// unknown, but the folder gives it away.
			return nil, errors.New("that session belongs to an agent-net worker; only the worker's own process can connect as it")
		}
		if p.Mode == "" {
			// A plugin from before the mode existed, or one that cannot tell
			// (OpenCode): say "unknown" and not nothing. An empty mode is
			// reserved for a machine on an older agent-net.
			p.Mode = protocol.ModeUnknown
		}
		// A session whose process asks to stay off the network is not
		// registered at all. A worker started by this daemon is always
		// registered: its caller waits for it.
		// OpenCode's shared service can register another process's saved
		// session; its own environment does not identify a private judge.
		ignored := ""
		switch {
		case isJudgeDir(p.Cwd):
			ignored = "its folder is a difficulty judge folder"
		case winfo == nil && d.sessionIgnored(pid):
			ignored = "its process asks to stay off the network"
		}
		if ignored != "" {
			d.logPluginNoSession(p, pid, ignored)
			return map[string]any{"node_id": d.cfg.NodeID, "session_id": "", "version": d.helloVersion()}, nil
		}
		title := d.pluginTitle(p.Name, p.Cwd)
		if winfo != nil {
			title = "" // a worker's task is its title; the harness name adds nothing
		}
		repo, noProject := d.sessionRepo(p.Cwd, true)
		token, _ := procToken(pid)
		reportedMode := p.Mode
		if winfo == nil {
			p.Mode = d.herdrHostedPluginMode(pid, reportedMode)
		}
		ls := &localSession{stopToken: token, reportedMode: reportedMode, conn: lc, contextTokens: p.ContextTokens, contextLimit: p.ContextLimit, info: protocol.SessionInfo{
			OpenCodeActivity: p.OpenCodeActivity, Harness: p.Client, NativeID: p.NativeID, PID: pid, Cwd: p.Cwd, Name: title,
			Status: status, Delivery: "plugin", Repo: repo, NoProject: noProject,
			Mode: p.Mode, Model: protocol.CleanModel(p.Model), Worker: winfo}}
		k := key(p.Client, p.NativeID)
		// The shared service keeps a stopped session loaded and its plugin says
		// hello again and again. Say so on the new record, unless the plugin
		// reports a turn after the stop or works now: that is use, and ends the
		// stop.
		if p.Client == "opencode" && wk == nil {
			if at, stopped := d.ownerStoppedAt(p.Client, p.NativeID); stopped {
				if p.OpenCodeActivity > at || status == "busy" {
					d.liftOpenCodeStop(p.Client, p.NativeID)
					if p.OpenCodeActivity <= at {
						// The gateway keeps the session closed until it sees
						// activity after the close.
						ls.info.OpenCodeActivity = max(time.Now().UnixMilli(), at+1)
					}
				} else {
					ls.ownerStopped = true
				}
			}
		}
		if wk != nil && wk.sessionID != "" {
			// An adopted worker comes back under the ID it had, even if the
			// gateway lost its record meanwhile.
			ls.sessionID = wk.sessionID
			ls.info.SessionID = wk.sessionID
		}
		d.mu.Lock()
		old := d.sessions[k]
		// Keep the real activity time across a reconnect: the daemon restart
		// that re-registers the plugin must not make an idle session look
		// active. The state database has it even when this daemon never saw
		// the session before.
		ls.lastActive = d.activity[k]
		if old != nil {
			ls.sessionID = old.sessionID
			// A plugin reconnect (a reload, or a service restart) does not
			// clear a wait: the state lives in the daemon, and a session that
			// is really working again sends status busy.
			ls.info.Waiting = old.info.Waiting
			ls.lastWait = old.lastWait
			if status == "busy" {
				// The new process says it works: the wait belongs to the
				// process before and its reason is solved. It may come back
				// after the turn, so keep its start.
				if old.info.Waiting != nil {
					ls.lastWait = old.info.Waiting
				}
				ls.info.Waiting = nil
			}
			ls.workerWaiting = old.workerWaiting
			ls.harnessActivity = old.harnessActivity
			ls.requestedModel = old.requestedModel
			if old.lastActive.After(ls.lastActive) {
				ls.lastActive = old.lastActive
			}
		}
		d.sessions[k] = ls
		d.mu.Unlock()
		if old != nil && old.conn != nil {
			old.conn.closeAfterHello()
		}
		lc.bind(p.Client, ls)
		d.pushSession(ls)
		sid := d.currentSessionID(ls)
		if sid == "" {
			reason := "the gateway gave no session ID"
			if last := d.lastUpsertError(ls); last != "" {
				reason += " (the last session report was refused: " + last + ")"
			}
			d.logPluginNoSession(p, pid, reason)
		}
		if wk != nil {
			d.workerSessionReady(wk, sid)
		}
		res := map[string]any{"node_id": d.cfg.NodeID, "session_id": sid, "version": d.helloVersion()}
		d.helloAnnounced(res, p.Client, p.NativeID)
		return res, nil
	}
	return nil, fmt.Errorf("unknown client %q", p.Client)
}

// logHelloRefusal logs a hello that the daemon refused, for the clients whose
// refusals were silent. A plugin's refusal is logged with the process that said
// it, once until its session's hello succeeds (a refused plugin says hello again
// at once). A worker's start also keeps the refusal for its failure reason. An
// MCP server is logged by logMCPHello.
func (lc *localConn) logHelloRefusal(raw json.RawMessage, err error) {
	var p helloParams
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	switch p.Client {
	case "mcp":
		lc.d.logMCPHello(raw, err)
	case "pi", "opencode":
		key := p.Client + " " + p.NativeID
		if err == nil {
			lc.d.pluginHellos.forget(key)
			return
		}
		pid, _ := peerPID(lc.c)
		lc.d.noteWorkerHello(pid, p.Client, p.NativeID, "was refused: "+err.Error())
		line := fmt.Sprintf("plugin hello refused: client=%s native_id=%s pid=%d pgid=%d cwd=%s: %v", p.Client, p.NativeID, pid, processPgid(pid), p.Cwd, err)
		if lc.d.pluginHellos.changed(key, line) {
			lc.d.Logf("%s", line)
		}
	}
}

// pluginHelloLog keeps the refusal last logged for each plugin session. A
// plugin that is refused says hello again, and the same refusal every time
// would fill the log. A hello that succeeds clears its session's entry.
type pluginHelloLog struct {
	mu   sync.Mutex
	last map[string]string
}

// changed records line for the session and reports whether it differs from the
// one last recorded.
func (l *pluginHelloLog) changed(key, line string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]string{}
	}
	if l.last[key] == line {
		return false
	}
	l.last[key] = line
	return true
}

// forget clears the session's entry after a hello that succeeded.
func (l *pluginHelloLog) forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.last, key)
}

// logPluginNoSession logs a plugin hello that the daemon answered without a
// session ID, so the plugin has no session and nothing registers. The reason says
// why.
func (d *Daemon) logPluginNoSession(p helloParams, pid int, reason string) {
	d.Logf("plugin hello answered without a session ID: client=%s native_id=%s pid=%d pgid=%d cwd=%s: %s", p.Client, p.NativeID, pid, processPgid(pid), p.Cwd, reason)
	d.noteWorkerHello(pid, p.Client, p.NativeID, "was answered without a session ID: "+reason)
}

// processPgid is the process group of pid, or 0 when it is not known.
func processPgid(pid int) int {
	if pid <= 0 {
		return 0
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return 0
	}
	return pgid
}

// mcpHelloLog is the plugin hello log, kept for each MCP session.
type mcpHelloLog = pluginHelloLog

// logMCPHello suppresses repeated refusals independently for each session.
func (d *Daemon) logMCPHello(raw json.RawMessage, err error) {
	var p helloParams
	if json.Unmarshal(raw, &p) != nil || p.Client != "mcp" {
		return
	}
	who := p.Harness
	if p.NativeID != "" {
		who += " " + p.NativeID
	}
	if err == nil {
		d.mcpHellos.forget(who)
		return
	}
	line := fmt.Sprintf("mcp hello refused: %s: %v", who, err)
	if d.mcpHellos.changed(who, line) {
		d.Logf("%s", line)
	}
}

// helloCodexMCP is the hello of `agent-net mcp --codex`. Codex starts one such
// process per thread, as a child of the shared app server, and tells it nothing
// about the thread. The shim learns the thread from the _meta of its first tool
// call (set by Codex, not by the model) and says hello again with it
// (decision 0012, C3). In its first hello it can only name the start that
// launched the thread, with start_ref (decision 0249). Two checks:
//
//   - the parent process is the app server that this daemon is connected to.
//     The daemon reads that process ID from the control socket (the kernel
//     knows who listens), so no process name is trusted;
//   - the thread, if named, is one this daemon discovered.
//
// A hello with no thread is allowed after the first check; it can only make
// calls that need no session. A known start_ref matches it to the start's
// session, but does not bind it: every tool call names its thread, and a bound
// first connection would put the charter in the instructions, which stay fixed
// for the thread's life.
func (lc *localConn) helloCodexMCP(p helloParams, pid int) (any, error) {
	d := lc.d
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	ca, err := d.codexServerChild(pid, deadline.C, tick.C)
	if err != nil {
		return nil, err
	}
	if p.NativeID == "" {
		lc.mu.Lock()
		lc.client = "mcp"
		lc.peerPID = pid
		lc.mu.Unlock()
		ls, thread, reason := d.matchCodexStart(p.StartRef, deadline.C, tick.C)
		d.logCodexHello(p, pid, thread, reason)
		if ls == nil {
			return map[string]any{"node_id": d.cfg.NodeID, "version": d.helloVersion()}, nil
		}
		d.noteMCPHello(thread)
		return d.mcpHelloResult(ls, "codex", p.Version), nil
	}
	// A new thread may call a tool before the discovery loop has processed
	// thread/started or the gateway has registered it. Ask the loop to list
	// again and wait briefly; a claimed ID is never enough to register it.
	select {
	case ca.kick <- struct{}{}:
	default:
	}
	var ls *localSession
	for {
		if ca.isThread(p.NativeID) {
			d.mu.Lock()
			ls = d.sessions[key("codex", p.NativeID)]
			ready := ls != nil && ls.sessionID != ""
			d.mu.Unlock()
			if ready {
				break
			}
		}
		select {
		case <-deadline.C:
			return nil, errors.New("the daemon has not discovered or registered this Codex thread (is it open in a window and the gateway reachable?)")
		case <-tick.C:
		}
	}
	lc.bind("mcp", ls)
	lc.mu.Lock()
	lc.peerPID = pid
	lc.mu.Unlock()
	d.noteMCPHello(p.NativeID)
	d.logCodexHello(p, pid, p.NativeID, "")
	return d.mcpHelloResult(ls, "codex", p.Version), nil
}

// codexServerChild checks that pid is a child of the shared Codex app server
// this daemon is connected to. The daemon reads that process ID from the
// control socket (the kernel knows who listens), so no process name is trusted.
func (d *Daemon) codexServerChild(pid int, deadline, tick <-chan time.Time) (*codexAdapter, error) {
	ca := d.codexAdapter()
	if ca == nil {
		return nil, errors.New("this daemon has no Codex support")
	}
	// Codex may have just started its shared server while discovery is still
	// between connection attempts. Wait for the kernel-identified server,
	// never accepting the caller's claim as evidence of its identity.
	srv := ca.serverPID()
	for srv == 0 && d.cfg.CodexHome != "" {
		select {
		case <-deadline:
			return nil, errors.New("peer check failed: this daemon is not connected to a Codex app server")
		case <-tick:
			srv = ca.serverPID()
		}
	}
	if srv == 0 {
		return nil, errors.New("peer check failed: this daemon is not connected to a Codex app server")
	}
	ppid, err := parentPID(pid)
	if err != nil {
		return nil, fmt.Errorf("cannot read the parent process: %w", err)
	}
	if ppid != srv {
		return nil, errors.New("peer check failed: the parent process is not the Codex app server that this daemon is connected to")
	}
	return ca, nil
}

// helloCTOCodex is the hello of `agent-net cto-mcp --codex`, a child of the
// shared app server like every thread's MCP process. It says hello with no
// thread first, then again before each tool call with the thread Codex named
// for that call. Only the CTO's active thread is bound.
func (lc *localConn) helloCTOCodex(p helloParams, pid int) (any, error) {
	d := lc.d
	lc.mu.Lock()
	lc.ctoThread = ""
	lc.mu.Unlock()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	if _, err := d.codexServerChild(pid, deadline.C, tick.C); err != nil {
		return nil, err
	}
	// A thread's first turn can call a tool while its start is still being
	// stored, so wait while no thread is the CTO's yet.
	for active := d.activeCTOCodexThread(); p.NativeID != "" && p.NativeID != active; active = d.activeCTOCodexThread() {
		if active != "" {
			return nil, errors.New("this Codex thread is not the CTO's thread")
		}
		select {
		case <-deadline.C:
			return nil, errors.New("this Codex thread is not the CTO's thread")
		case <-tick.C:
		}
	}
	lc.mu.Lock()
	lc.client, lc.peerPID, lc.ctoCodex, lc.ctoThread = "cto-mcp", pid, true, p.NativeID
	lc.mu.Unlock()
	return map[string]any{"version": d.helloVersion(), "protocol": protocol.LocalProtocol}, nil
}

// ctoPeer says whether this cto-mcp channel may use the CTO's tools now. It is
// asked on every call, since the CTO can leave a thread or a job at any time.
func (lc *localConn) ctoPeer() error {
	lc.mu.Lock()
	client, pid, codex, thread := lc.client, lc.peerPID, lc.ctoCodex, lc.ctoThread
	lc.mu.Unlock()
	if client == "cto-mcp" && !codex && lc.d.isCTOPeer(pid) {
		return nil
	}
	if client == "cto-mcp" && codex && thread != "" && thread == lc.d.activeCTOCodexThread() {
		return nil
	}
	return errors.New("CTO tool requires the CTO server's process tree, or the CTO's active Codex thread")
}

// checkPluginPeer checks that the process behind a plugin connection is the
// harness it claims. Pi: the command line mentions pi. OpenCode: the
// executable file is named opencode (the binary is opencode or opencode.exe;
// the command line is not a reliable name for it).
func (d *Daemon) checkPluginPeer(client string, pid int) error {
	switch client {
	case "pi":
		if !strings.Contains(strings.ToLower(d.cmdline(pid)), "pi") {
			return errors.New("peer check failed: the connecting process is not Pi")
		}
	case "opencode":
		exe := strings.ToLower(filepath.Base(d.exe(pid)))
		if !strings.HasPrefix(exe, "opencode") {
			return errors.New("peer check failed: the connecting process is not OpenCode")
		}
	}
	return nil
}

func validStatus(s string) bool { return protocol.ValidStatus(s) }

// pluginTitle is the title a plugin gave its session, cleaned (control
// characters removed, at most protocol.MaxModelLen bytes), or "" when the
// plugin only said the folder. The title is not the name: the gateway names
// the session after its project (decision 0024) and shows this title in the
// TASK column until the agent announces a task. Plugins may send "<folder>",
// "<folder>: <title>" or the title alone.
func (d *Daemon) pluginTitle(name, cwd string) string {
	name = protocol.CleanModel(name)
	if name == "" {
		return ""
	}
	project := d.repo.Lookup(cwd).Project
	if project == "" {
		project = filepath.Base(cwd)
	}
	folder := filepath.Base(cwd)
	if name == folder || name == project {
		return ""
	}
	for _, prefix := range []string{folder + ": ", project + ": "} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			return protocol.CleanModel(rest)
		}
	}
	return name
}

func (lc *localConn) bind(client string, ls *localSession) {
	lc.mu.Lock()
	lc.client, lc.ls = client, ls
	lc.mu.Unlock()
}

func (d *Daemon) currentSessionID(ls *localSession) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return ls.sessionID
}

func (lc *localConn) boundID() (string, error) {
	lc.mu.Lock()
	ls := lc.ls
	lc.mu.Unlock()
	if ls == nil {
		return "", errors.New("this method needs a bound session")
	}
	id := lc.d.currentSessionID(ls)
	if id == "" {
		return "", errors.New("the gateway has not registered this session yet (is the gateway reachable?)")
	}
	return id, nil
}

func (lc *localConn) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	ph, ok := ctx.Value(phasesKey{}).(*callPhases)
	if !ok {
		ph = &callPhases{}
		ctx = context.WithValue(ctx, phasesKey{}, ph)
	}
	defer lc.d.slowCall(method, time.Now(), ph)
	d := lc.d
	if method == protocol.OpTopicsSubscribe {
		return lc.subscribeTopics(ctx)
	}
	lc.mu.Lock()
	client, ls, agyID := lc.client, lc.ls, lc.agyNativeID
	lc.mu.Unlock()
	if client == "mcp" && agyID != "" {
		lc.bindInteractiveAgy()
		lc.mu.Lock()
		ls = lc.ls
		lc.mu.Unlock()
	}
	if client == "cto-mcp" {
		lc.mu.Lock()
		codex := lc.ctoCodex
		lc.mu.Unlock()
		if method == "hello" && codex {
			return lc.hello(raw)
		}
		if method != "cto_tool" {
			return nil, errors.New("method not available to CTO channel")
		}
		return lc.ctoTool(ctx, raw)
	}
	if res, ok, err := lc.dispatchOperator(ctx, method, raw); ok {
		return res, err
	}
	if method == "agy_hook" {
		if client != "cli" {
			return nil, errors.New("agy hook requires cli")
		}
		lc.mu.Lock()
		pid := lc.peerPID
		lc.mu.Unlock()
		return d.prepareAntigravityHook(raw, pid)
	}
	if method == protocol.OpClientError {
		return lc.clientError(ctx, client, raw)
	}
	if method == protocol.OpEnterFailure {
		return lc.enterFailure(client, raw)
	}
	if method == protocol.MethodToolDecide {
		return lc.toolDecideCall(ctx, client, ls, raw)
	}
	if method == protocol.MethodPolicy {
		return lc.policyCall(ctx, client, ls, raw)
	}
	if method == protocol.MethodCompaction {
		return lc.compactionCall(ctx, client, raw)
	}
	if method == protocol.MethodCharterText {
		return lc.charterTextCall(ctx, client, ls)
	}
	if method == protocol.MethodWaiting {
		return lc.waitingCall(ctx, client, ls, raw)
	}
	if method == protocol.MethodUrgentTake {
		return lc.urgentTakeCall(ctx, client, ls, raw)
	}
	readOnly := map[string]bool{"info": true, "list": true, "get": true, "messages": true, "message_status": true,
		"nodes": true, "restart": true, "projects": true, "events": true, protocol.OpWorkers: true, "pick_quota": true, protocol.MethodPendingStarts: true,
		// agent-net prices reads the prices view of machines_find.
		"machines_find": true}
	if client == "cli" && !readOnly[method] && !strings.HasPrefix(method, "mcp_") &&
		method != "project_add" && method != "project_remove" &&
		method != protocol.OpSend && method != protocol.OpWorkerStart && method != protocol.OpWorkerStop &&
		method != protocol.OpWorkerDefect && method != protocol.OpTestSlot && method != protocol.OpTestRun &&
		method != protocol.OpWorkerProfiles && method != protocol.OpWorkerProfileAdd && method != protocol.OpWorkerProfileRemove {
		return nil, fmt.Errorf("method %q is not available to cli clients", method)
	}
	// Sender identity is never taken from params: the bound session is used.
	switch method {
	case protocol.OpTestSlot:
		if client != "cli" {
			return nil, errors.New("test slots are for command-line clients")
		}
		return withOptionalJSON(ctx, raw, "bad test_slot params", func(_ context.Context, p protocol.TestSlotRequest) (protocol.TestSlotResult, error) {
			return d.acquireTestSlotReq(ctx, lc, p), nil
		})

	case protocol.OpTestRun:
		if client != "cli" {
			return nil, errors.New("test runs are recorded for command-line clients")
		}
		return withOptionalJSON(ctx, raw, "bad test_run params", func(ctx context.Context, p protocol.TestRun) (protocol.TestRunResult, error) {
			return d.recordTestRun(ctx, lc, p)
		})

	case "info":
		return protocol.OperatorInfo{Connected: d.Connected(), NodeID: d.cfg.NodeID, Hostname: d.hostName(),
			GatewayURL: d.cfg.GatewayURL, Sessions: d.Sessions(), Version: d.helloVersion(),
			Protocol: protocol.LocalProtocol, OwnerSession: d.ownerSessionID(), Launch: !d.cfg.NoLaunch}, nil

	case "nodes", "restart":
		return d.dispatchUpgrade(ctx, method, client, raw)

	case "status":
		// Status, mode and model are all optional; the ones present change.
		var p struct {
			Status        string  `json:"status"`
			Mode          *string `json:"mode"`
			Model         *string `json:"model"`
			Name          *string `json:"name"`
			ContextTokens *int64  `json:"context_tokens"`
			ContextLimit  *int64  `json:"context_limit"`
		}
		if json.Unmarshal(raw, &p) != nil || (p.Status == "" && p.Mode == nil && p.Model == nil && p.Name == nil && p.ContextTokens == nil && p.ContextLimit == nil) ||
			(p.Status != "" && !validStatus(p.Status)) {
			return nil, errors.New("status must be idle, busy, shell, dormant or unknown")
		}
		if p.Mode != nil && !protocol.ValidMode(*p.Mode) {
			return nil, errors.New("mode must be foreground, background or unknown")
		}
		if ls == nil || ls.conn != lc {
			return nil, errors.New("only plugin clients report their status")
		}
		d.mu.Lock()
		statusSession := ls.sessionID
		statusPID, reportedMode, isWorker := ls.info.PID, ls.reportedMode, ls.info.Worker != nil
		if reportedMode == "" {
			reportedMode = ls.info.Mode // a session that did not come from this hello
		}
		d.mu.Unlock()
		if p.Mode != nil {
			reportedMode = *p.Mode
		}
		// A session in agent-net's own herdr shows the herdr window, not what
		// its plugin says. The answer is read here, outside the lock, at the
		// moment the plugin reports: no poll watches a plugin session.
		hostedMode := reportedMode
		if !isWorker && (p.Status != "" || p.Mode != nil) {
			hostedMode = d.herdrHostedPluginMode(statusPID, reportedMode)
		}
		if p.Status == "idle" && d.openCodeTurnIdle(statusSession) {
			p.Status = "busy"
		} else if p.Status == "busy" {
			if w := d.workerBySession(statusSession); w != nil && w.harness == "opencode" {
				d.resetIdleNotice(w)
				d.wmu.Lock()
				w.turnAwaitingStart = false
				d.wmu.Unlock()
			}
		}
		d.mu.Lock()
		previousStatus := ls.info.Status
		statusChanged := false
		if p.Status != "" {
			statusChanged = previousStatus != p.Status
			ls.statusRevision++
			ls.info.Status = p.Status
			if p.Status == "busy" {
				// Working again: the user answered, or the session moved on.
				// Remember the wait it cleared: the same wait reported after
				// this turn keeps its start. A later busy report keeps it too.
				if ls.info.Waiting != nil {
					ls.lastWait = ls.info.Waiting
				}
				ls.info.Waiting = nil
				ls.info.LastCompactedAt, ls.info.LastCompactedReason = 0, ""
				ls.turnStartedLocked()
			} else if p.Status == "idle" && previousStatus == "busy" {
				ls.turnIdleLocked()
				// The turn ended. A permission or form that blocked it is
				// over (denied or interrupted). Only an explicit ask, which
				// the session raised to wait for its owner, outlives the turn.
				if w := ls.info.Waiting; w != nil && w.Blocking {
					ls.info.Waiting = nil
				}
			}
		}
		if (p.Mode != nil || p.Status != "") && ls.info.Worker == nil { // a worker is always background
			ls.reportedMode = reportedMode
			ls.info.Mode = hostedMode
		}
		if p.Model != nil {
			ls.info.Model = protocol.CleanModel(*p.Model)
		}
		if p.ContextTokens != nil {
			ls.contextTokens = *p.ContextTokens
		}
		if p.ContextLimit != nil {
			ls.contextLimit = *p.ContextLimit
		}
		if p.Name != nil && ls.info.Worker == nil {
			ls.info.Name = d.pluginTitle(*p.Name, ls.info.Cwd)
		}
		cwd := ls.info.Cwd
		harness, native := ls.info.Harness, ls.info.NativeID
		activeAt := time.Now()
		// Only a turn boundary is activity; a quiet session that goes dormant
		// or idle, or says hello again, did nothing.
		statusActivity := statusChanged && statusIsActivity(previousStatus, p.Status)
		liftStop := false
		if statusActivity {
			if p.Status == "busy" {
				liftStop = ls.ownerStopped && harness == "opencode"
				ls.ownerStopped = false
				if ls.info.Harness == "opencode" {
					ls.info.OpenCodeActivity = activeAt.UnixMilli()
				}
			}
			ls.harnessActivity = activeAt
			d.recordActivityLocked(ls, activeAt)
		}
		d.mu.Unlock()
		if statusActivity {
			d.saveActivity(harness, native, activeAt)
		}
		if liftStop {
			d.liftOpenCodeStop(harness, native)
		}
		repo, noProject := d.sessionRepo(cwd, true)
		d.mu.Lock()
		ls.info.Repo, ls.info.NoProject = repo, noProject
		d.mu.Unlock()
		d.pushSessionChanged(ls)
		return nil, nil

	case "compacted":
		// A plugin reports that an automatic compaction finished. Pi is the
		// only harness that runs it inside the session process.
		var p struct {
			OK            bool   `json:"ok"`
			Reason        string `json:"reason"`
			At            int64  `json:"at"`
			Detail        string `json:"detail"`
			ContextTokens int64  `json:"context_tokens"`
			ContextLimit  int64  `json:"context_limit"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil, errors.New("bad compacted params")
		}
		if ls == nil || ls.conn != lc {
			return nil, errors.New("only plugin clients report a compaction")
		}
		if p.OK && p.Reason != "" {
			at := p.At
			if at == 0 {
				at = time.Now().Unix()
			}
			d.noteCompacted(ls.info.Harness, ls.info.NativeID, at, p.Reason)
		} else if p.Detail != "" {
			d.Logf("auto compaction %s %s: %s", ls.info.Harness, ls.info.NativeID, p.Detail)
		}
		d.mu.Lock()
		if p.ContextTokens > 0 {
			ls.contextTokens = p.ContextTokens
		}
		if p.ContextLimit > 0 {
			ls.contextLimit = p.ContextLimit
		}
		d.mu.Unlock()
		return nil, nil

	case "turn_error", "turn_ok":
		// A plugin tells how a turn went. A usage limit in the error text
		// limits the session until it resets (limits.go).
		if ls == nil || ls.conn != lc {
			return nil, errors.New("only plugin clients report turn results")
		}
		if method == "turn_ok" {
			d.turnSucceeded(ls)
			return nil, nil
		}
		var p struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil, errors.New("bad turn_error")
		}
		d.turnFailed(ls, p.Text)
		return nil, nil

	case "harness_end":
		if ls == nil || ls.conn != lc {
			return nil, errors.New("only plugin clients report session shutdown")
		}
		lc.mu.Lock()
		lc.ended = true
		lc.mu.Unlock()
		return nil, nil

	case "owner_prompt":
		if ls == nil || ls.conn != lc || d.infoOf(ls).Harness != "pi" {
			return nil, errors.New("only a bound Pi plugin reports owner input")
		}
		sid := d.currentSessionID(ls)
		if sid == "" {
			return nil, nil
		}
		d.ownerTyped(ctx, ls, sid, "")
		return nil, nil

	case "harness_activity":
		if ls == nil || ls.conn != lc {
			return nil, errors.New("only plugin clients report harness activity")
		}
		d.touchHarness(ls, time.Now())
		return nil, nil

	case "announce":
		sid, err := lc.boundID()
		if err != nil {
			return nil, err
		}
		var p protocol.ProfileAnnounce
		if json.Unmarshal(raw, &p) != nil || strings.TrimSpace(p.Task) == "" {
			return nil, errors.New("announce needs a task")
		}
		p.SessionID = sid
		// The function comes from the project's AGENTS.md, never from the agent.
		p.Function = ""
		res, err := d.call(ctx, "profile.announce", p)
		if err != nil {
			return nil, err
		}
		d.markAnnounced(ls)
		// An announce without waiting clears an earlier one: the session went
		// on to something else. A blocked answer is not that: the session still
		// waits, so its wait keeps its start.
		if ls != nil {
			w := protocol.CleanWaiting(p.Waiting)
			if w == nil && blockedAnswer(p.Task) {
				w = d.sessionWait(ls)
			}
			d.setWaiting(ls, w)
			d.touchSession(ls, time.Now())
		}
		return res, nil

	case "list":
		var p protocol.QueryAgents
		if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
			return nil, errors.New("bad list params")
		}
		result, err := d.call(ctx, "query.agents", p)
		lc.mu.Lock()
		tui := lc.tui && lc.client == "cli"
		lc.mu.Unlock()
		if err == nil && tui {
			var agents protocol.AgentsResult
			if json.Unmarshal(result, &agents) == nil {
				// It reads and writes the store: the list does not wait.
				d.goBackground(func() { d.notifyWaiting(agents.Agents) })
			}
		}
		if err == nil && client != "cli" {
			var page protocol.AgentsResult
			if err = json.Unmarshal(result, &page); err != nil {
				return nil, err
			}
			for i := range page.Agents {
				page.Agents[i].Waiting = nil
			}
			return page, nil
		}
		return result, err

	case "pick_quota":
		return callOptionalJSON[protocol.QueryPickQuota](ctx, d, "query.pick_quota", raw, "bad pick_quota params")

	case protocol.MethodPendingStarts:
		return d.pendingStarts(ctx), nil

	case "projects":
		return callOptionalJSON[protocol.QueryProjects](ctx, d, "query.projects", raw, "bad projects params")

	case "settings_read":
		return withOptionalJSON(ctx, raw, "bad settings_read params", func(ctx context.Context, q protocol.SettingsReadRequest) ([]protocol.SettingView, error) {
			return d.readSettings(ctx, q, false)
		})
	case "agent_graph":
		return withOptionalJSON(ctx, raw, "bad agent_graph params", d.agentGraph)

	case "events":
		return callOptionalJSON[protocol.QueryEvents](ctx, d, "query.events", raw, "bad events params")

	case "get":
		var p protocol.QueryAgent
		if json.Unmarshal(raw, &p) != nil || p.SessionID == "" {
			return nil, errors.New("get needs session_id")
		}
		data, err := d.call(ctx, "query.agent", p)
		if err != nil || client == "cli" {
			return data, err
		}
		var result struct {
			Agent protocol.AgentView `json:"agent"`
		}
		if err = json.Unmarshal(data, &result); err != nil {
			return nil, err
		}
		result.Agent.Waiting = nil
		return result, nil

	case "file_send":
		return d.localFileSend(ctx, lc, raw)

	case "message_file":
		return d.localMessageFile(ctx, lc, raw)

	case "send":
		return d.localSend(ctx, lc, raw)

	case "reply":
		return d.localReply(ctx, lc, raw)

	case "withdraw":
		return d.localWithdraw(ctx, lc, raw)

	case "messages":
		var p protocol.QueryMessages
		if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
			return nil, errors.New("bad messages params")
		}
		if client != "cli" {
			sid, err := lc.boundID()
			if err != nil {
				return nil, err
			}
			p.SessionID = sid
		}
		return d.call(ctx, "query.messages", p)

	case "message_status":
		var p protocol.QueryMessage
		if json.Unmarshal(raw, &p) != nil || p.MessageID == "" {
			return nil, errors.New("message_status needs message_id")
		}
		data, err := d.call(ctx, "query.message", p)
		if client != "cli" {
			if err != nil {
				return nil, err
			}
			sid, boundErr := lc.boundID()
			if boundErr != nil {
				return nil, boundErr
			}
			var result protocol.MessageResult
			if err = json.Unmarshal(data, &result); err != nil {
				return nil, err
			}
			if result.Message.From != sid && result.Message.To != sid {
				return nil, errors.New("message is not in this session's conversations")
			}
			return result, nil
		}
		if err == nil || !strings.Contains(err.Error(), "unknown message") {
			return data, err
		}
		if gateErr := lc.operatorGate("message_status"); gateErr != nil {
			return nil, err
		}
		return d.call(ctx, "query.owner_message", p)
	}
	if res, ok, err := lc.dispatchMCP(ctx, client, method, raw); ok {
		return res, err
	}
	if res, ok, err := lc.dispatchProject(ctx, client, method, raw); ok {
		return res, err
	}
	if res, ok, err := lc.dispatchActions(ctx, client, method, raw); ok {
		return res, err
	}
	if res, ok, err := lc.dispatchToolRead(ctx, client, method, raw); ok {
		return res, err
	}
	if res, ok, err := lc.dispatchCatalogRead(ctx, method, raw); ok {
		return res, err
	}
	if res, ok, err := lc.dispatchDelivery(ctx, client, method, raw); ok {
		return res, err
	}
	return nil, fmt.Errorf("unknown method %q", method)
}

func (d *Daemon) logSlowOperatorCall(method string, start time.Time, phases ...*callPhases) {
	if elapsed := time.Since(start); elapsed > time.Second {
		line := fmt.Sprintf("slow operator call %q: %s", method, elapsed.Round(time.Millisecond))
		for _, ph := range phases {
			if text := ph.String(); text != "" {
				line += " phases=" + text
			}
		}
		d.Logf("%s", line)
	}
}

// cacheOperatorRead identifies the reads shared by command-line clients. Only
// reads belong here: identical calls in flight become one.
func cacheOperatorRead(method string) bool {
	switch method {
	case protocol.OpWorkers, "usage", "usage_top", "list", "counts", protocol.OpCTOSettings,
		"projects", "nodes", protocol.OpWorkerProfiles, protocol.OpChangesOwnerFind, "session_text":
		return true
	}
	return false
}

// withOptionalJSON decodes params that a call may leave out. Empty params give
// the zero value. bad is the error for params that do not decode.
func withOptionalJSON[P, R any](ctx context.Context, raw json.RawMessage, bad string, fn func(context.Context, P) (R, error)) (any, error) {
	var p P
	if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
		return nil, errors.New(bad)
	}
	return fn(ctx, p)
}

// callOptionalJSON sends optional params to the gateway as frame.
func callOptionalJSON[P any](ctx context.Context, d *Daemon, frame string, raw json.RawMessage, bad string) (any, error) {
	return withOptionalJSON(ctx, raw, bad, func(ctx context.Context, p P) (json.RawMessage, error) {
		return d.call(ctx, frame, p)
	})
}

// withCTOArgs decodes a CTO action's arguments with decodeCTOArgs, then calls fn.
func withCTOArgs[P, R any](ctx context.Context, action string, raw json.RawMessage, fn func(context.Context, P) (R, error), required ...string) (any, error) {
	var p P
	if err := decodeCTOArgs(action, raw, &p, required...); err != nil {
		return nil, err
	}
	return fn(ctx, p)
}

// withCTOArgsPtr is withCTOArgs for a handler that takes a pointer.
func withCTOArgsPtr[P, R any](ctx context.Context, action string, raw json.RawMessage, fn func(context.Context, *P) (R, error), required ...string) (any, error) {
	var p P
	if err := decodeCTOArgs(action, raw, &p, required...); err != nil {
		return nil, err
	}
	return fn(ctx, &p)
}

// withJSON decodes a frame body strictly into a P, then calls fn. A body that
// does not decode is the error, and fn does not run.
func withJSON[P, R any](ctx context.Context, raw []byte, fn func(context.Context, P) (R, error)) (any, error) {
	var p P
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	return fn(ctx, p)
}

// withJSONErr is withJSON for a handler that returns only an error.
func withJSONErr[P any](ctx context.Context, raw []byte, fn func(context.Context, P) error) error {
	var p P
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	return fn(ctx, p)
}
