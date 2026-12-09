package daemon

import (
	"encoding/json"
	"testing"
)

// helloFor says hello for a Pi session and returns the answer.
func helloFor(t *testing.T, n *node, native, cwd string) (*localClient, map[string]any) {
	t.Helper()
	lc := dialLocal(t, n.sock)
	raw := lc.mustCall("hello", map[string]any{
		"client": "pi", "harness": "pi", "native_id": native, "cwd": cwd, "status": "idle"})
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return lc, out
}

// A session that announced keeps that state when its plugin reconnects (a
// reload) and across a daemon restart, so its tool results carry no reminder
// again. A session that never announced still gets it.
func TestAnnounceStateSurvivesReconnectAndRestart(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})

	lc, first := helloFor(t, n, "announced", "/work/a")
	if first["announced"] == true {
		t.Fatalf("hello before the announce says announced: %v", first)
	}
	lc.mustCall("announce", map[string]any{"task": "fixing the login bug"})

	_, again := helloFor(t, n, "announced", "/work/a")
	if again["announced"] != true {
		t.Fatalf("hello after the announce does not say announced: %v", again)
	}

	n.restart()

	_, after := helloFor(t, n, "announced", "/work/a")
	if after["announced"] != true {
		t.Fatalf("hello after a daemon restart does not say announced: %v", after)
	}

	_, fresh := helloFor(t, n, "fresh", "/work/b")
	if fresh["announced"] == true {
		t.Fatalf("a session that never announced says announced: %v", fresh)
	}
}

// The hello of an agy session that the daemon has not bound yet carries the
// announced state too, so its MCP server does not bring the reminder back
// after an upgrade switch.
func TestAgyHelloSaysTheSessionAnnounced(t *testing.T) {
	d := &Daemon{announcedSessions: map[string]bool{key("agy", "c1"): true}}
	lc := &localConn{d: d}
	res, err := lc.helloInteractiveAgy(helloParams{NativeID: "c1"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["announced"] != true {
		t.Fatalf("agy hello after the announce: %v", res)
	}
	res, err = lc.helloInteractiveAgy(helloParams{NativeID: "c2"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["announced"] == true {
		t.Fatalf("agy hello of a session that never announced: %v", res)
	}
}
