package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// stopRig is the owner's shared OpenCode service: one process hosts every
// session, so each session has its own plugin connection from that process. The
// fake service answers the stop, and reports a fill of 85% for every session so
// that the daemon's own compaction would start a turn in any idle one.
type stopRig struct {
	n         *workerNode
	dirs, ids map[string]string
	mu        sync.Mutex
	compacted map[string]int
}

func newStopRig(t *testing.T, natives ...string) *stopRig {
	t.Helper()
	r := &stopRig{dirs: map[string]string{}, ids: map[string]string{}, compacted: map[string]int{}}
	g := startGateway(t, t.TempDir(), "")
	r.n = startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} })
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	mux := http.NewServeMux()
	fakeOpenCodeCapabilities(mux, false, func(*http.Request) bool { return true }, func(w http.ResponseWriter, req *http.Request) {})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, req *http.Request) {
		path := strings.TrimPrefix(req.URL.Path, "/api/")
		reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		switch {
		case path == "session/active":
			reply(map[string]any{})
		case path == "model":
			reply([]map[string]any{{"providerID": "fake", "id": "m1", "limit": map[string]any{"context": 1000000}}})
		case strings.HasPrefix(path, "session/") && strings.HasSuffix(path, "/message"):
			reply([]map[string]any{{"id": "msg_1", "type": "assistant", "tokens": map[string]any{"input": 850000}}})
		case strings.HasPrefix(path, "session/") && strings.HasSuffix(path, "/compact"):
			r.mu.Lock()
			r.compacted[strings.Split(path, "/")[1]]++
			r.mu.Unlock()
			reply(map[string]any{"id": "cmp"})
		case strings.HasPrefix(path, "session/"):
			reply(map[string]any{"id": strings.Split(path, "/")[1], "model": map[string]any{"providerID": "fake", "id": "m1"}})
		default:
			http.NotFound(w, req)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	writeOwnerOpenCodeService(t, state, server.URL)
	for _, native := range natives {
		r.dirs[native] = t.TempDir()
		_, r.ids[native] = helloOpenCode(t, r.n.node, native, r.dirs[native])
	}
	return r
}

func (r *stopRig) compactions(native string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.compacted[native]
}

func (r *stopRig) stop(t *testing.T, native string) {
	t.Helper()
	if _, err := r.n.node.d.sessionStopLocal(context.Background(), r.ids[native]); err != nil {
		t.Fatal(err)
	}
	if gatewayOnline(t, r.n, r.ids[native]) {
		t.Fatalf("%s is still online after the stop", native)
	}
}

// rehello is what the shared server's plugin does every few minutes: a new
// connection for a session that is still loaded, with no new turn in it.
func (r *stopRig) rehello(t *testing.T, native string) {
	t.Helper()
	if _, id := helloOpenCode(t, r.n.node, native, r.dirs[native]); id != r.ids[native] {
		t.Fatalf("hello registered %s as %q, want %q", native, id, r.ids[native])
	}
}

// A stop must stick. The session stays loaded in the shared server, whose
// plugin says hello again, and the daemon's own idle compaction would start a
// turn in it: a turn counts as use and brings the session back online. The
// other sessions of the server are unaffected.
func TestOpenCodeStopSticksThroughRehelloAndCompaction(t *testing.T) {
	r := newStopRig(t, "ses_dot", "ses_other")
	d := r.n.node.d
	r.stop(t, "ses_dot")
	r.rehello(t, "ses_dot")
	d.autoCompactOnce(context.Background())
	if got := r.compactions("ses_dot"); got != 0 {
		t.Fatalf("the daemon compacted the stopped session %d times", got)
	}
	if gatewayOnline(t, r.n, r.ids["ses_dot"]) {
		t.Fatal("the stopped session is online again")
	}
	if got := r.compactions("ses_other"); got != 1 {
		t.Fatalf("the other session was compacted %d times, want 1", got)
	}
	if !gatewayOnline(t, r.n, r.ids["ses_other"]) {
		t.Fatal("stopping one session took another session of the server offline")
	}
}

// The mark is durable: a daemon that restarts says nothing to the sessions the
// owner stopped, so it keeps the mark in its state database.
func TestOpenCodeStopMarkSurvivesADaemonRestart(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	d := r.n.node.d
	r.stop(t, "ses_dot")
	d.mu.Lock()
	delete(d.sessions, key("opencode", "ses_dot")) // what a restart forgets
	d.mu.Unlock()
	r.rehello(t, "ses_dot")
	d.autoCompactOnce(context.Background())
	if got := r.compactions("ses_dot"); got != 0 {
		t.Fatalf("the restarted daemon compacted the stopped session %d times", got)
	}
}

// A turn in the session is use: the session comes back online and the daemon
// treats it like any other again.
func TestOpenCodeStopEndsWhenTheSessionWorksAgain(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	d := r.n.node.d
	r.stop(t, "ses_dot")
	lc, _ := helloOpenCode(t, r.n.node, "ses_dot", r.dirs["ses_dot"])
	time.Sleep(5 * time.Millisecond) // the turn starts after the stop, by the clock
	lc.mustCall("status", map[string]any{"status": "busy"})
	eventually(t, "the session is online after a turn", func() bool { return gatewayOnline(t, r.n, r.ids["ses_dot"]) })
	lc.mustCall("status", map[string]any{"status": "idle"})
	d.autoCompactOnce(context.Background())
	if got := r.compactions("ses_dot"); got != 1 {
		t.Fatalf("a session in use again was compacted %d times, want 1", got)
	}
}

// Enter, resume and a wake lift the stop too.
func TestOpenCodeStopEndsWhenTheOwnerReopensIt(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	d := r.n.node.d
	r.stop(t, "ses_dot")
	start, err := d.ctoResume(context.Background(), r.ids["ses_dot"], false, nil, "")
	if err != nil || start.Status != "started" || start.Attached {
		t.Fatalf("resume: %+v %v", start, err)
	}
	r.rehello(t, "ses_dot")
	d.autoCompactOnce(context.Background())
	if got := r.compactions("ses_dot"); got != 1 {
		t.Fatalf("a reopened session was compacted %d times, want 1", got)
	}
}

// A request from the owner to a stopped session wakes it, and the wake lifts
// the stop. Nothing else does: the stop sticks through hellos and compaction
// (see above).
func TestOpenCodeStopEndsWhenARequestIsSentToIt(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	d := r.n.node.d
	plugin, _ := helloOpenCode(t, r.n.node, "ses_dot", r.dirs["ses_dot"])
	r.stop(t, "ses_dot")
	m := sendResult(t, r.n.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: r.ids["ses_dot"], Body: "are you there"}))
	select {
	case push := <-plugin.Pushes:
		if push.ID != m.ID {
			t.Fatalf("delivered %+v, want %s", push, m.ID)
		}
	case <-time.After(scaled(10 * time.Second)):
		t.Fatalf("request not delivered; state %s", messageState(t, r.n.cli, m.ID))
	}
	if !gatewayOnline(t, r.n, r.ids["ses_dot"]) {
		t.Fatal("the gateway still shows the session offline")
	}
	d.autoCompactOnce(context.Background())
	if got := r.compactions("ses_dot"); got != 1 {
		t.Fatalf("a woken session was compacted %d times, want 1", got)
	}
}

// A peer's request does not wake a session the owner stopped: a peer must not
// bring it back. The sender is told the session is not woken.
func TestOpenCodeStopStaysWhenAPeerSendsARequest(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	r.stop(t, "ses_dot")
	pi, _ := helloPi(t, r.n.node, "np", "/work/pi", true)
	pi.mustCall("send", map[string]any{"to": r.ids["ses_dot"], "type": "request", "body": "are you there"})
	select {
	case push := <-pi.Pushes:
		if !strings.Contains(push.Body, "not woken") {
			t.Fatalf("the notice to the sender does not say the session is not woken: %s", push.Body)
		}
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("the sender was not told that the session is not woken")
	}
	if gatewayOnline(t, r.n, r.ids["ses_dot"]) {
		t.Fatal("a peer's request brought the stopped session back")
	}
}
