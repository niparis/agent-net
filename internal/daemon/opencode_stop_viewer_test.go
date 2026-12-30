package daemon

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestOpenCodeStopClosesHostedHerdrPaneAndLogs(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "herdr.log")
	bin := filepath.Join(dir, "herdr")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuote(logFile) + "\nprintf '{\"result\":{}}\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	logs := &syncLogBuf{}
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.Logger = log.New(logs, "", 0)
		c.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	})
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	mux := http.NewServeMux()
	fakeOpenCodeCapabilities(mux, false, func(*http.Request) bool { return true }, http.NotFound)
	server := httptest.NewServer(mux)
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	_, sid := helloOpenCode(t, n.node, "ses_herdr", t.TempDir())
	ownSock := filepath.Join(dir, "agent-net-herdr.sock")
	n.d.herdrOwnMu.Lock()
	n.d.herdrOwnSocket = ownSock
	n.d.herdrOwnMu.Unlock()
	n.d.recordHerdrPane(sid, herdrOpenedPane{bin: bin, socket: ownSock, pane: "w1:p9", tab: "w1:t9"})

	if _, err := n.d.sessionStopLocal(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.d.hostedPane(sid); ok {
		t.Fatal("hosted herdr pane record was not cleared on stop")
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("herdr was not called to close the hosted pane: %v", err)
	}
	if !strings.Contains(string(raw), "pane close w1:p9") {
		t.Fatalf("herdr calls did not close pane w1:p9:\n%s", raw)
	}
	wantLog := "opencode.stop session=" + sid + " native=ses_herdr panes=1"
	if !strings.Contains(logs.String(), wantLog) {
		t.Fatalf("daemon log missing %q:\n%s", wantLog, logs.String())
	}
}

// A pane in the owner's own herdr must never be closed (decision 0154).
func TestOpenCodeStopLeavesOwnersHerdrPaneAlone(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "herdr.log")
	bin := filepath.Join(dir, "herdr")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuote(logFile) + "\nprintf '{\"result\":{}}\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	logs := &syncLogBuf{}
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.Logger = log.New(logs, "", 0)
		c.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	})
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	mux := http.NewServeMux()
	fakeOpenCodeCapabilities(mux, false, func(*http.Request) bool { return true }, http.NotFound)
	server := httptest.NewServer(mux)
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	_, sid := helloOpenCode(t, n.node, "ses_owner_herdr", t.TempDir())
	ownSock := filepath.Join(dir, "agent-net-herdr.sock")
	ownerSock := filepath.Join(dir, "owner-herdr.sock")
	n.d.herdrOwnMu.Lock()
	n.d.herdrOwnSocket = ownSock
	n.d.herdrOwnMu.Unlock()
	n.d.recordHerdrPane(sid, herdrOpenedPane{bin: bin, socket: ownerSock, pane: "w1:p2", tab: "w1:t2"})

	if _, err := n.d.sessionStopLocal(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logFile); err == nil {
		raw, _ := os.ReadFile(logFile)
		t.Fatalf("stop touched the owner's herdr pane:\n%s", raw)
	}
	wantLog := "opencode.stop session=" + sid + " native=ses_owner_herdr panes=0"
	if !strings.Contains(logs.String(), wantLog) {
		t.Fatalf("daemon log missing %q:\n%s", wantLog, logs.String())
	}
}

func TestOpenCodeStopThenResumeStartsFresh(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	d := r.n.node.d
	d.cfg.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	sid := r.ids["ses_dot"]
	r.stop(t, "ses_dot")

	start, err := d.ctoResume(context.Background(), sid, false, nil, "")
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if start.Status != "started" || start.Attached {
		t.Fatalf("resume after stop = %+v, want started with Attached=false", start)
	}
	if note := resumeNote("Resumed", "ses_dot", start); strings.Contains(note, "already running") {
		t.Fatalf("resume note still claims session was already running: %q", note)
	}
	eventually(t, "resumed session online at gateway", func() bool {
		return gatewayOnline(t, r.n, sid)
	})
	if d.isOwnerStopped(d.sessionByID(sid)) {
		t.Fatal("session is still marked owner-stopped after resume")
	}
	r.rehello(t, "ses_dot")
	d.autoCompactOnce(context.Background())
	if got := r.compactions("ses_dot"); got != 1 {
		t.Fatalf("a resumed session was compacted %d times, want 1", got)
	}
}
