package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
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

// startFakeOpenCodeViewer spawns a process whose argv matches
// `opencode --server <serverURL> --session <native>` without running the real
// opencode binary.
func startFakeOpenCodeViewer(t *testing.T, serverURL, native string) int {
	t.Helper()
	fakeName := filepath.Join(t.TempDir(), "opencode")
	cmd := exec.Command("sh")
	cmd.Args = []string{fakeName, "-c", "while read x; do :; done", "--", "--server", serverURL, "--session", native}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	eventually(t, "fake opencode viewer live", func() bool {
		_, live := procToken(cmd.Process.Pid)
		return live
	})
	return cmd.Process.Pid
}

func TestOpenCodeStopEndsViewerProcessAndLogs(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	logs := &syncLogBuf{}
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.Logger = log.New(logs, "", 0)
		c.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	})
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	mux := http.NewServeMux()
	fakeOpenCodeCapabilities(mux, false, func(*http.Request) bool { return true }, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"interrupted":true}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	dir := t.TempDir()
	_, stopSID := helloOpenCode(t, n.node, "ses_stop", dir)
	helloOpenCode(t, n.node, "ses_keep", dir)

	stopPID := startFakeOpenCodeViewer(t, server.URL, "ses_stop")
	keepPID := startFakeOpenCodeViewer(t, server.URL, "ses_keep")

	if _, err := n.d.sessionStopLocal(context.Background(), stopSID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stopped viewer exited", func() bool {
		_, live := procToken(stopPID)
		return !live
	})
	if _, live := procToken(keepPID); !live {
		t.Fatal("stopping ses_stop ended the viewer of ses_keep")
	}
	wantLog := "opencode.stop session=" + stopSID + " native=ses_stop"
	if !strings.Contains(logs.String(), wantLog) {
		t.Fatalf("daemon log missing %q:\n%s", wantLog, logs.String())
	}
}

func TestOpenCodeStopClosesHostedHerdrPane(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "herdr.log")
	bin := filepath.Join(dir, "herdr")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuote(logFile) + "\nprintf '{\"result\":{}}\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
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
}

func TestOpenCodeStopThenResumeStartsFresh(t *testing.T) {
	r := newStopRig(t, "ses_dot")
	d := r.n.node.d
	d.cfg.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	sid := r.ids["ses_dot"]
	r.stop(t, "ses_dot")

	start, err := d.ctoResume(context.Background(), sid, false, nil)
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

// Verify openCodeSessionViewer does not match unrelated processes or the
// shared service itself.
func TestOpenCodeSessionViewerMatching(t *testing.T) {
	serviceURL := "http://127.0.0.1:49374"
	cases := []struct {
		name   string
		args   []string
		native string
		want   bool
	}{
		{"matching viewer", []string{"/usr/bin/opencode", "--server", serviceURL, "--session", "ses_1"}, "ses_1", true},
		{"matching equals form", []string{"opencode", "--server=" + serviceURL, "--session=ses_1"}, "ses_1", true},
		{"localhost alias", []string{"opencode", "--server", "http://localhost:49374", "--session", "ses_1"}, "ses_1", true},
		{"other session", []string{"opencode", "--server", serviceURL, "--session", "ses_2"}, "ses_1", false},
		{"other port", []string{"opencode", "--server", "http://127.0.0.1:49375", "--session", "ses_1"}, "ses_1", false},
		{"service process", []string{"opencode", "service", "start"}, "ses_1", false},
		{"non-opencode binary", []string{"grep", "--server", serviceURL, "--session", "ses_1"}, "ses_1", false},
		{"empty native", []string{"opencode", "--server", serviceURL, "--session", ""}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := openCodeSessionViewer(tc.args, serviceURL, tc.native); got != tc.want {
				t.Fatalf("openCodeSessionViewer(%q, %q, %q) = %v, want %v", tc.args, serviceURL, tc.native, got, tc.want)
			}
		})
	}
}

func TestOpenCodeStopLeavesNoViewerBeforeTimeout(t *testing.T) {
	// Ensure stop also terminates a viewer whose --session uses the equals form
	// and ignores a matching process whose session ID differs only by suffix.
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	})
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	mux := http.NewServeMux()
	fakeOpenCodeCapabilities(mux, false, func(*http.Request) bool { return true }, http.NotFound)
	server := httptest.NewServer(mux)
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	_, stopSID := helloOpenCode(t, n.node, "ses_ab", t.TempDir())
	fakeName := filepath.Join(t.TempDir(), "opencode")
	spawn := func(args ...string) int {
		cmd := exec.Command("sh")
		cmd.Args = append([]string{fakeName, "-c", "while read x; do :; done", "--"}, args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		eventually(t, "viewer live", func() bool { _, live := procToken(cmd.Process.Pid); return live })
		return cmd.Process.Pid
	}
	eqPID := spawn("--server="+server.URL, "--session=ses_ab")
	prefixPID := spawn("--server", server.URL, "--session", "ses_ab2")

	start := time.Now()
	if _, err := n.d.sessionStopLocal(context.Background(), stopSID); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stop took too long: %s", elapsed)
	}
	eventually(t, "equals-form viewer exited", func() bool { _, live := procToken(eqPID); return !live })
	if _, live := procToken(prefixPID); !live {
		t.Fatal("prefix match stopped ses_ab2 viewer")
	}
	// Make sure unused protocol import isn't an issue if anything changes.
	_ = protocol.ModeBackground
}
