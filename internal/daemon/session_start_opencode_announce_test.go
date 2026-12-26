package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func openCodeRegisterFixture(t *testing.T) (*testGateway, *workerNode, string, string) {
	t.Helper()
	state := t.TempDir()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} })
	return g, n, state, dir
}

// A start in a folder with another OpenCode session registers from the
// POST /api/session answer without waiting for a listing or a plugin hello.
// When the plugin later says hello with that native ID, it binds to the same
// session ID.
func TestOpenCodeStartRegistersFromAPIAnswerWithoutHello(t *testing.T) {
	_, n, state, dir := openCodeRegisterFixture(t)
	_, otherSID := helloOpenCode(t, n.node, "ses_other", dir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /openapi.json":
			http.NotFound(w, r)
		case "POST /api/session":
			fmt.Fprintf(w, `{"data":{"id":"ses_from_api","location":{"directory":%q}}}`, dir)
		case "GET /api/session":
			t.Errorf("start must not list sessions: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	r := protocol.StartedSession{ID: "start_oc_api", Harness: "opencode", Project: "shop", Path: dir}
	if _, err := n.d.startOwnerOpenCode(context.Background(), r, "", "", "", false, false, false); err != nil {
		t.Fatal(err)
	}
	var got protocol.StartedSession
	eventually(t, "start registers from API answer without hello", func() bool {
		cur, err := n.d.sessionStartGet(context.Background(), "start_oc_api")
		if err != nil {
			return false
		}
		got = cur
		return cur.Status == "started" || cur.Status == "failed"
	})
	if got.Status != "started" || got.NativeID != "ses_from_api" || got.SessionID == "" {
		t.Fatalf("start result = %+v, want started ses_from_api with session_id", got)
	}
	if got.SessionID == otherSID {
		t.Fatalf("start reused the other session's ID %s", otherSID)
	}
	if sid := n.d.SessionID("opencode", "ses_from_api"); sid != got.SessionID {
		t.Fatalf("SessionID(opencode, ses_from_api) = %q, want %q", sid, got.SessionID)
	}

	// A later plugin hello for the same native ID binds to that row.
	_, helloSID := helloOpenCode(t, n.node, "ses_from_api", dir)
	if helloSID != got.SessionID {
		t.Fatalf("plugin hello session_id = %q, want %q", helloSID, got.SessionID)
	}
	if ls := n.d.sessionByID(got.SessionID); ls == nil || ls.conn == nil {
		t.Fatalf("plugin hello did not bind connection to %s", got.SessionID)
	}
}

// A resume in a folder with another OpenCode session registers from the
// GET /api/session/{id} answer without waiting for a listing or a plugin hello.
func TestOpenCodeResumeRegistersFromAPIAnswerWithoutHello(t *testing.T) {
	g, n, state, dir := openCodeRegisterFixture(t)
	helloOpenCode(t, n.node, "ses_other", dir)
	wantSID, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "opencode", NativeID: "ses_resume", Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.NodeID(), wantSID); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /openapi.json":
			http.NotFound(w, r)
		case "GET /api/session/ses_resume":
			fmt.Fprintf(w, `{"data":{"id":"ses_resume","location":{"directory":%q}}}`, dir)
		case "GET /api/session":
			t.Errorf("resume must not list sessions: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	r := protocol.StartedSession{ID: "start_oc_res", Harness: "opencode", NativeID: "ses_resume", Project: "shop", Path: dir}
	got, err := n.d.startOwnerOpenCode(context.Background(), r, "", "", "", false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionID != wantSID {
		t.Fatalf("resume returned SessionID = %q, want %q immediately from API answer", got.SessionID, wantSID)
	}
	if sid := n.d.SessionID("opencode", "ses_resume"); sid != wantSID {
		t.Fatalf("SessionID(opencode, ses_resume) = %q, want %q", sid, wantSID)
	}

	_, helloSID := helloOpenCode(t, n.node, "ses_resume", dir)
	if helloSID != wantSID {
		t.Fatalf("plugin hello session_id = %q, want %q", helloSID, wantSID)
	}
	if ls := n.d.sessionByID(wantSID); ls == nil || ls.conn == nil {
		t.Fatalf("plugin hello did not bind connection to %s", wantSID)
	}
}
