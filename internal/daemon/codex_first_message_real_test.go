package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// TestRealCodexFirstMessageAndSecondTurn runs the real Codex app server with a
// local fake model (decision 0012), so no model is paid and the owner's Codex
// is never opened. scripts/check-codex-first-message.sh sets the binary.
//
// The start names this machine by the name the gateway shows, not its reported
// host name: that is the routing that once relayed a same-machine start to
// itself, so the thread got no turn and wrote no rollout.
func realCodexFirstMessageNode(t *testing.T) (*workerNode, *testGateway, string, string, string) {
	t.Helper()
	isolateCodexTest(t)
	bin := os.Getenv("AGENT_NET_REAL_CODEX_BIN")
	if bin == "" {
		t.Skip("set AGENT_NET_REAL_CODEX_BIN to the real codex binary to run this check")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("codex binary %s: %v", bin, err)
	}
	home, codexHome := shortDir(t), shortDir(t)
	model := &mockModel{}
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	cfg := fmt.Sprintf(`model_provider = "mock"
model = "mock-model"
approval_policy = "never"
sandbox_mode = "read-only"

[model_providers.mock]
name = "mock"
base_url = "%s/v1"
wire_api = "responses"
requires_openai_auth = false
`, ms.URL)
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// The shared app server, in its own process group so it and its children
	// go away. It listens on a loopback WebSocket; a Unix proxy at the control
	// socket path lets the daemon dial it as its shared server. The sandbox
	// here refuses the app server's own Unix listener.
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	srv := exec.Command(bin, "app-server", "--listen", "ws://"+addr)
	srv.Env = append(os.Environ(), "HOME="+home, "CODEX_HOME="+codexHome,
		"XDG_CONFIG_HOME="+home+"/.config", "XDG_STATE_HOME="+home+"/.state", "XDG_DATA_HOME="+home+"/.data")
	srv.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-srv.Process.Pid, syscall.SIGKILL); srv.Wait() })
	waitFor(t, "the app server listens", 30*time.Second, func() bool {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	})
	proxyUnixToTCP(t, codexSocketPath(codexHome), addr)
	waitFor(t, "the app server accepts a connection", 30*time.Second, func() bool {
		rpc, err := dialCodexSocket(context.Background(), codexSocketPath(codexHome), "test", nil)
		if err != nil {
			return false
		}
		rpc.close()
		return true
	})

	set := shortSet
	set.StartTimeout = 120 * time.Second
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = map[string]string{"codex": bin}
		c.CodexHome = codexHome
		c.CodexInterval = 20 * time.Millisecond
	})
	repo := newRepo(t, "probe")
	n.register(t, repo)
	var renamed protocol.NodeRenameResult
	mustJSON(t, n.cli.mustCall("node_rename", protocol.NodeRenameRequest{NodeID: n.d.NodeID(), Name: "Codex-Probe"}), &renamed)
	cto := registerCTO(t, n.d)

	return n, g, codexHome, cto, repo
}

func TestRealCodexFirstMessageAndSecondTurn(t *testing.T) {
	n, g, codexHome, cto, repo := realCodexFirstMessageNode(t)

	const first = "first probe: reply in one word."
	r, err := n.d.sessionStart(context.Background(), protocol.SessionStartRequest{
		Project: repo, Harness: "codex", NodeID: "Codex-Probe", CTOProposal: true, FirstMessage: first,
	})
	if err != nil || r.Status != "started" || r.SessionID == "" || r.NativeID == "" {
		t.Fatalf("start: %+v %v", r, err)
	}
	requireOnlyMessageFrom(t, g, n.d.NodeID(), r.SessionID, first, cto)
	file, answers, _ := waitCodexRollout(t, codexHome, r.NativeID, func(answers []string, text string) bool {
		return strings.Contains(text, first) && len(answers) > 0
	})
	t.Logf("rollout %s holds the first turn; the model answered %d time(s): %q", file, len(answers), answers[0])

	const second = "second probe: reply in one word."
	mustJSON(t, n.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: r.SessionID, Body: second}), &struct{}{})
	file, answers, _ = waitCodexRollout(t, codexHome, r.NativeID, func(answers []string, text string) bool {
		return strings.Contains(text, second) && len(answers) > 1
	})
	t.Logf("rollout %s holds the second turn; the model answered %d time(s): %q", file, len(answers), answers[1])
}

// proxyUnixToTCP serves the control socket the daemon dials and forwards its
// WebSocket bytes to the app server's loopback listener.
func proxyUnixToTCP(t *testing.T, socket, addr string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer down.Close()
				up, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{})
				go func() {
					io.Copy(up, down)
					up.Close()
					close(done)
				}()
				io.Copy(down, up)
				down.Close()
				<-done
			}()
		}
	}()
}

// waitCodexRollout waits for the thread's rollout file to satisfy done, and
// returns the file, the assistant messages in it and its whole text.
func waitCodexRollout(t *testing.T, home, native string, done func(answers []string, text string) bool) (file string, answers []string, text string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		file, answers, text = readCodexRollout(home, native)
		if file != "" && done(answers, text) {
			return file, answers, text
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("no rollout for thread %s under %s satisfied the turn check; last file %q", native, filepath.Join(home, "sessions"), file)
	return "", nil, ""
}

// readCodexRollout returns the thread's rollout file, its assistant messages
// and its whole text; an empty file means the thread has no rollout yet.
func readCodexRollout(home, native string) (file string, answers []string, text string) {
	root := filepath.Join(home, "sessions")
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") || !strings.Contains(d.Name(), native) {
			return nil
		}
		file = path
		return filepath.SkipAll
	})
	if file == "" {
		return "", nil, ""
	}
	f, err := os.Open(file)
	if err != nil {
		return "", nil, ""
	}
	defer f.Close()
	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		b.WriteString(sc.Text())
		b.WriteByte('\n')
		var ev struct {
			Payload struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Message string `json:"message"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		var parts []string
		if ev.Payload.Message != "" {
			parts = append(parts, ev.Payload.Message)
		}
		for _, c := range ev.Payload.Content {
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
		if ev.Payload.Role == "assistant" || ev.Payload.Type == "agent_message" {
			answers = append(answers, strings.Join(parts, ""))
		}
	}
	return file, answers, b.String()
}

func TestRealCodexMergerCharterDelivery(t *testing.T) {
	n, g, codexHome, _, repo := realCodexFirstMessageNode(t)
	r, err := n.d.sessionStart(context.Background(), protocol.SessionStartRequest{Project: repo, Harness: "codex", CTOProposal: true, FirstMessage: "Start work."})
	if err != nil || r.Status != "started" {
		t.Fatalf("start: %+v %v", r, err)
	}
	waitCodexRollout(t, codexHome, r.NativeID, func(a []string, _ string) bool { return len(a) > 0 })
	sid := r.SessionID
	project := filepath.Base(repo)
	if err := g.gw.Store().SetMerger(protocol.MergerSetRequest{Project: project, NodeID: n.d.NodeID(), SessionID: sid}, "owner"); err != nil {
		t.Fatal(err)
	}
	n.d.charterEpoch.Add(1)
	m := protocol.Message{ID: "merger-real-1", Body: "Review the change."}
	a := n.d.adapters["codex"].(*codexAdapter)
	result := a.Deliver(context.Background(), protocol.SessionInfo{Harness: "codex", NativeID: r.NativeID, SessionID: sid, Repo: protocol.RepoInfo{Project: project}}, m)
	if !result.Delivered {
		t.Fatalf("queue: %s", result.Detail)
	}
	_, _, text := waitCodexRollout(t, codexHome, r.NativeID, func(a []string, text string) bool {
		return strings.Contains(text, m.Body) && strings.Contains(text, strings.Split(protocol.MergerBrief, "\n")[0])
	})
	if !strings.Contains(text, protocol.CharterChangedNotice) {
		t.Fatal("missing charter change notice")
	}
	t.Log("step assign merger and deliver: Codex rollout contains the changed charter, merger brief and message; errors: none")
}

func TestRealCodexDeliveryStateFindsTakenMessage(t *testing.T) {
	n, _, codexHome, _, repo := realCodexFirstMessageNode(t)
	r, err := n.d.sessionStart(context.Background(), protocol.SessionStartRequest{
		Project: repo, Harness: "codex", NodeID: "Codex-Probe", CTOProposal: true, FirstMessage: "Start the thread.",
	})
	if err != nil || r.Status != "started" {
		t.Fatalf("start: %+v %v", r, err)
	}
	waitCodexRollout(t, codexHome, r.NativeID, func(answers []string, _ string) bool { return len(answers) > 0 })
	a := n.d.codexAdapter()
	m := protocol.Message{ID: "msg-real-state", Body: "Find this message.", From: "agent-a"}
	result := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: r.NativeID, SessionID: r.SessionID}, m)
	if !result.Delivered {
		t.Fatalf("delivery: %s", result.Detail)
	}
	waitCodexRollout(t, codexHome, r.NativeID, func(answers []string, text string) bool {
		return len(answers) > 1 && strings.Contains(text, m.Body)
	})
	queued, status, found, err := codexDeliveryState(context.Background(), a.client(), r.NativeID, m.ID, time.Time{})
	if err != nil || !found || queued != "" {
		t.Fatalf("state: queued=%q status=%q found=%v err=%v", queued, status, found, err)
	}

}
