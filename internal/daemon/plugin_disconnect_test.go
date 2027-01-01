package daemon

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

type pluginDisconnectFixture struct {
	d  *Daemon
	lc *localConn
	ls *localSession
	k  string

	mu             sync.Mutex
	events         []string
	removes        []protocol.SessionRemove
	upserts        int
	blockUpsert    int
	upsertStarted  chan struct{}
	startOnce      sync.Once
	releaseUpsert  chan struct{}
	releaseOnce    sync.Once
	removeSeen     chan struct{}
	removeSeenOnce sync.Once
}

func newPluginDisconnectFixture(t *testing.T, native, sid string, blockUpsert int) *pluginDisconnectFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	sock := testsock.Path(t, "d.sock")
	t.Setenv("AGENT_NET_SOCKET", sock)

	f := &pluginDisconnectFixture{
		k:             key("opencode", native),
		blockUpsert:   blockUpsert,
		upsertStarted: make(chan struct{}),
		releaseUpsert: make(chan struct{}),
		removeSeen:    make(chan struct{}),
	}
	t.Cleanup(f.release)

	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        sock,
		ClaudeSessionsDir: filepath.Join(t.TempDir(), "sessions"),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch typ {
			case "session.upsert":
				f.mu.Lock()
				f.upserts++
				n := f.upserts
				f.mu.Unlock()
				if n == f.blockUpsert {
					f.startOnce.Do(func() { close(f.upsertStarted) })
					<-f.releaseUpsert
					f.mu.Lock()
					f.events = append(f.events, "upsert")
					f.mu.Unlock()
				}
				return json.RawMessage(`{"session_id":"` + sid + `"}`), true, nil
			case "session.remove":
				f.mu.Lock()
				f.events = append(f.events, "remove")
				f.removes = append(f.removes, params.(protocol.SessionRemove))
				f.mu.Unlock()
				f.removeSeenOnce.Do(func() { close(f.removeSeen) })
				return nil, true, nil
			}
			return nil, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)

	c1, c2 := net.Pipe()
	t.Cleanup(func() { c2.Close() })
	srv := &localServer{d: d, conns: map[*localConn]bool{}}
	lc := &localConn{d: d, c: c1, srv: srv, acks: map[string]chan ack{}, closed: make(chan struct{}), replied: make(chan struct{})}
	srv.conns[lc] = true
	ls := &localSession{
		conn: lc,
		info: protocol.SessionInfo{Harness: "opencode", NativeID: native, Cwd: "/work/shop",
			Name: "shop", Status: "idle", Delivery: "plugin", Mode: protocol.ModeBackground},
	}
	d.mu.Lock()
	d.sessions[f.k] = ls
	d.mu.Unlock()
	lc.bind("opencode", ls)

	f.d = d
	f.lc = lc
	f.ls = ls
	return f
}

func (f *pluginDisconnectFixture) release() {
	f.releaseOnce.Do(func() { close(f.releaseUpsert) })
}

func (f *pluginDisconnectFixture) snapshot() ([]string, []protocol.SessionRemove) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...), append([]protocol.SessionRemove(nil), f.removes...)
}

func (f *pluginDisconnectFixture) startBlockedUpsert(t *testing.T) chan struct{} {
	t.Helper()
	pushDone := make(chan struct{})
	go func() {
		f.d.pushSession(f.ls)
		close(pushDone)
	}()
	select {
	case <-f.upsertStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the blocked upsert did not start")
	}
	return pushDone
}

// A plugin session that disconnects while its second session.upsert is in
// flight waits for that upsert to finish before sending session.remove, and
// sends exactly one removal with Gone set.
func TestPluginDisconnectWaitsForInFlightUpsert(t *testing.T) {
	const sid = "s_plugin_race_1"
	f := newPluginDisconnectFixture(t, "plugin-race-1", sid, 2)
	f.d.pushSession(f.ls)
	if got := f.d.currentSessionID(f.ls); got != sid {
		t.Fatalf("first upsert gave session ID %q, want %q", got, sid)
	}

	pushDone := f.startBlockedUpsert(t)
	f.lc.cleanup()

	select {
	case <-f.removeSeen:
		f.release()
		<-pushDone
		t.Fatal("session.remove ran before the in-flight upsert finished")
	case <-time.After(150 * time.Millisecond):
	}

	f.release()
	select {
	case <-pushDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the second upsert did not finish")
	}
	select {
	case <-f.removeSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("session.remove was never sent after the in-flight upsert finished")
	}
	f.d.Stop()

	events, removes := f.snapshot()
	if len(events) != 2 || events[0] != "upsert" || events[1] != "remove" {
		t.Fatalf("gateway call order = %v, want [upsert remove]", events)
	}
	if len(removes) != 1 || removes[0].SessionID != sid || !removes[0].Gone {
		t.Fatalf("removes = %+v, want one removal for %s with Gone=true", removes, sid)
	}
}

// A plugin session that disconnects while its first session.upsert is in
// flight has no session ID yet, so cleanup still owns the removal and sends
// Gone once the first upsert returns the ID.
func TestPluginDisconnectDuringFirstUpsertSendsGone(t *testing.T) {
	const sid = "s_plugin_first_1"
	f := newPluginDisconnectFixture(t, "plugin-first-1", sid, 1)

	pushDone := f.startBlockedUpsert(t)
	f.lc.cleanup()

	select {
	case <-f.removeSeen:
		f.release()
		<-pushDone
		t.Fatal("session.remove ran before the first upsert finished")
	case <-time.After(150 * time.Millisecond):
	}

	f.release()
	select {
	case <-pushDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the first upsert did not finish")
	}
	select {
	case <-f.removeSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("session.remove was never sent after the first upsert finished")
	}
	f.d.Stop()

	events, removes := f.snapshot()
	if len(events) != 2 || events[0] != "upsert" || events[1] != "remove" {
		t.Fatalf("gateway call order = %v, want [upsert remove]", events)
	}
	if len(removes) != 1 || removes[0].SessionID != sid || !removes[0].Gone {
		t.Fatalf("removes = %+v, want one removal for %s with Gone=true", removes, sid)
	}
}

// A plugin that reconnects as the same session while the old connection waits
// for its in-flight upsert must not be taken offline, even before the new
// connection's first upsert returns a session ID.
func TestPluginReconnectDuringDisconnectWaitIsNotRemoved(t *testing.T) {
	const sid = "s_plugin_reconnect_1"
	f := newPluginDisconnectFixture(t, "plugin-reconnect-1", sid, 2)
	f.d.pushSession(f.ls)

	pushDone := f.startBlockedUpsert(t)
	f.lc.cleanup()

	// Reconnect under the same identity before the new session has its ID.
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c2.Close() })
	lc2 := &localConn{d: f.d, c: c1, srv: f.lc.srv, acks: map[string]chan ack{}, closed: make(chan struct{}), replied: make(chan struct{})}
	ls2 := &localSession{
		conn: lc2,
		info: f.ls.info,
	}
	f.d.mu.Lock()
	f.d.sessions[f.k] = ls2
	f.d.mu.Unlock()
	lc2.bind("opencode", ls2)

	f.release()
	select {
	case <-pushDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the second upsert did not finish")
	}
	f.d.Stop()

	events, removes := f.snapshot()
	if len(removes) != 0 {
		t.Fatalf("reconnected session was removed: events=%v removes=%+v", events, removes)
	}
}

// A plugin session the owner ended (harness_end) or stopped still waits for an
// in-flight upsert, then goes offline without Gone or Lost.
func TestPluginDisconnectEndedOrStoppedOmitsGone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*pluginDisconnectFixture)
	}{
		{
			name: "ended",
			setup: func(f *pluginDisconnectFixture) {
				f.lc.mu.Lock()
				f.lc.ended = true
				f.lc.mu.Unlock()
			},
		},
		{
			name: "owner_stopped",
			setup: func(f *pluginDisconnectFixture) {
				f.d.mu.Lock()
				f.ls.ownerStopped = true
				f.d.mu.Unlock()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := "s_plugin_" + tc.name
			f := newPluginDisconnectFixture(t, "plugin-"+tc.name, sid, 2)
			f.d.pushSession(f.ls)
			tc.setup(f)

			pushDone := f.startBlockedUpsert(t)
			f.lc.cleanup()

			f.release()
			select {
			case <-pushDone:
			case <-time.After(2 * time.Second):
				t.Fatal("the second upsert did not finish")
			}
			select {
			case <-f.removeSeen:
			case <-time.After(2 * time.Second):
				t.Fatal("session.remove was never sent after the in-flight upsert finished")
			}
			f.d.Stop()

			events, removes := f.snapshot()
			if len(events) != 2 || events[0] != "upsert" || events[1] != "remove" {
				t.Fatalf("gateway call order = %v, want [upsert remove]", events)
			}
			if len(removes) != 1 || removes[0].SessionID != sid || removes[0].Gone || removes[0].Lost {
				t.Fatalf("removes = %+v, want one removal for %s with Gone=false and Lost=false", removes, sid)
			}
		})
	}
}

// Stopping the daemon while a disconnect is waiting for an in-flight upsert
// returns promptly instead of blocking on that wait.
func TestDaemonStopNotHeldUpByDisconnectWait(t *testing.T) {
	const sid = "s_plugin_stop_1"
	f := newPluginDisconnectFixture(t, "plugin-stop-1", sid, 2)
	f.d.pushSession(f.ls)

	pushDone := f.startBlockedUpsert(t)
	f.lc.cleanup()

	stopped := make(chan struct{})
	go func() {
		f.d.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		f.release()
		<-pushDone
		t.Fatal("d.Stop() was held up by a disconnect waiting on an in-flight upsert")
	}
	f.release()
	<-pushDone

	_, removes := f.snapshot()
	if len(removes) != 0 {
		t.Fatalf("removes = %+v, want none when daemon stopped during wait", removes)
	}
}
