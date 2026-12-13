package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const ownerStopExe = "/opt/x/node_modules/@opencode/cli/bin/opencode.exe"

// busyAgain is the hello of a plugin whose session works again but reports no
// activity newer than the stop.
func busyAgain(t *testing.T, n *node, native string) {
	t.Helper()
	lc := dialLocal(t, n.sock)
	lc.AutoAck = true
	lc.mustCall("hello", map[string]any{"client": "opencode", "harness": "opencode", "native_id": native,
		"cwd": "/work/shop", "status": "busy", "opencode_activity": 1})
}

func ownerStopped(n *node, native string) bool {
	n.d.mu.Lock()
	defer n.d.mu.Unlock()
	ls := n.d.sessions[key("opencode", native)]
	return ls != nil && ls.ownerStopped
}

func TestOpenCodeBusyHelloLiftsOwnerStop(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{exe: ownerStopExe})
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	mux := http.NewServeMux()
	fakeOpenCodeCapabilities(mux, false, func(*http.Request) bool { return true }, http.NotFound)
	server := httptest.NewServer(mux)
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)
	_, id := helloOpenCode(t, n, "ses_owner", "/work/shop")

	cliClient(t, n).mustCall("session_stop", map[string]string{"session_id": id})
	if view, err := n.d.agentView(t.Context(), id); err != nil || view.Online {
		t.Fatalf("stopped session: %+v %v", view, err)
	}
	busyAgain(t, n, "ses_owner")

	if ownerStopped(n, "ses_owner") {
		t.Error("the busy session is still marked stopped by the owner")
	}
	eventually(t, "the gateway reopens the session", func() bool {
		view, err := n.d.agentView(t.Context(), id)
		return err == nil && view.Online
	})
}

// The stops are read once, at start, and a lift removes them for good.
func TestOpenCodeOwnerStoppedCacheSurvivesRestart(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{exe: ownerStopExe})
	_, id := helloOpenCode(t, n, "ses_owner", "/work/shop")
	n.d.recordOpenCodeStop(n.d.sessionByID(id))
	n.restart()
	// A hello answers from memory: the row it was loaded from can be gone.
	if _, err := n.d.st.db.Exec(`DELETE FROM session_owner_stopped`); err != nil {
		t.Fatal(err)
	}
	hello := func() { helloOpenCode(t, n, "ses_owner", "/work/shop") }
	hello()
	if !ownerStopped(n, "ses_owner") {
		t.Fatal("the stop did not survive the restart")
	}
	n.d.recordOpenCodeStop(n.d.sessionByID(id))
	busyAgain(t, n, "ses_owner")
	n.restart()
	hello()
	if ownerStopped(n, "ses_owner") {
		t.Fatal("a lifted stop came back")
	}
}
