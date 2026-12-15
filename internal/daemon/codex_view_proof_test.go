package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testpty"
	"github.com/niparis/agent-net/internal/testsock"
)

// TestCodexViewThreadCreationProof uses private Codex and herdr servers with a
// local model. The proof script captures what a remote viewer would show.
func TestCodexViewThreadCreationProof(t *testing.T) {
	codex, herdr := os.Getenv("AGENT_NET_REAL_CODEX_BIN"), os.Getenv("AGENT_NET_HERDR_BIN")
	if codex == "" || herdr == "" || os.Getenv("AGENT_NET_TMUX_BIN") == "" || os.Getenv("AGENT_NET_PROOF_DIR") == "" {
		t.Skip("run scripts/codex-view-proof.sh")
	}
	testsock.Skip(t)
	testpty.Skip(t)
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("%dx%d", size.w, size.h), func(t *testing.T) {
			codexViewProof(t, codex, herdr, size.w, size.h)
		})
	}
}

func codexViewProof(t *testing.T, codex, herdr string, width, height int) {
	t.Helper()
	root := shortDir(t)
	home, config, codexHome := filepath.Join(root, "home"), filepath.Join(root, "config"), filepath.Join(root, "codex")
	for _, path := range []string{home, config, codexHome, filepath.Join(config, "herdr")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": config, "XDG_STATE_HOME": filepath.Join(root, "state"), "XDG_DATA_HOME": filepath.Join(root, "data"), "CODEX_HOME": codexHome, "SHELL": "/bin/sh", "TERM": "xterm-256color", "LANG": "C.UTF-8", "AGENT_NET_CONFIG_DIR": filepath.Join(root, "an-config"), "AGENT_NET_STATE_DIR": filepath.Join(root, "an-state"), "AGENT_NET_SOCKET": filepath.Join(root, "an.sock"), "AGENT_NET_GATEWAY_DATA": filepath.Join(root, "gateway"), "AGENT_NET_CLAUDE_SESSIONS_DIR": filepath.Join(root, "claude")} {
		t.Setenv(key, value)
	}
	for _, key := range []string{"HERDR_CONFIG_PATH", "HERDR_SESSION", "HERDR_SOCKET_PATH", "HERDR_ENV", "HERDR_PANE_ID", "TMUX"} {
		t.Setenv(key, "")
	}
	if err := os.WriteFile(filepath.Join(config, "herdr", "config.toml"), []byte("onboarding = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	model := httptest.NewServer(&mockModel{})
	t.Cleanup(model.Close)
	cfg := fmt.Sprintf("model_provider = \"mock\"\nmodel = \"mock-model\"\napproval_policy = \"never\"\nsandbox_mode = \"read-only\"\n[model_providers.mock]\nname = \"mock\"\nbase_url = %q\nwire_api = \"responses\"\nrequires_openai_auth = false\n", model.URL+"/v1")
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	serverLog := filepath.Join(root, "codex-server.log")
	logFile, err := os.Create(serverLog)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "codex.sock")
	control := filepath.Join(codexHome, "app-server-control")
	if err := os.MkdirAll(control, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(socket, filepath.Join(control, "app-server-control.sock")); err != nil {
		t.Fatal(err)
	}
	srv := exec.Command(codex, "app-server", "--listen", "unix://"+socket)
	srv.Stdout, srv.Stderr = logFile, logFile
	srv.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-srv.Process.Pid, syscall.SIGKILL)
		_ = srv.Wait()
		_ = logFile.Close()
		if t.Failed() {
			data, _ := os.ReadFile(serverLog)
			t.Logf("Codex server output: %s", data)
		}
	})
	d := codexProofDaemon(t, codexHome, herdr)
	a := newCodexAdapter(d)
	var rpc *codexRPC
	var dialErr error
	t.Cleanup(func() {
		if t.Failed() && dialErr != nil {
			t.Logf("Codex connection error: %v", dialErr)
		}
	})
	waitFor(t, "private Codex app server", 30*time.Second, func() bool {
		rpc, dialErr = dialCodexSocket(context.Background(), codexSocketPath(codexHome), "proof", a.onNote)
		return dialErr == nil
	})
	t.Cleanup(rpc.close)
	start := func() string {
		t.Helper()
		raw, err := rpc.call(context.Background(), "thread/start", map[string]any{"cwd": root})
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if err := json.Unmarshal(raw, &v); err != nil || v.Thread.ID == "" {
			t.Fatalf("thread start: %s: %v", raw, err)
		}
		return v.Thread.ID
	}
	turn := func(id, message string) {
		t.Helper()
		_, err := rpc.call(context.Background(), "turn/start", map[string]any{"threadId": id, "input": []map[string]any{{"type": "text", "text": message, "text_elements": []any{}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	tmuxSock := filepath.Join(root, "tmux.sock")
	tmux := func(args ...string) string {
		out, _ := exec.Command(os.Getenv("AGENT_NET_TMUX_BIN"), append([]string{"-S", tmuxSock}, args...)...).CombinedOutput()
		return string(out)
	}
	t.Cleanup(func() { tmux("kill-server"); _ = exec.Command(herdr, "--session", "agent-net", "server", "stop").Run() })
	screen := func() string { return tmux("capture-pane", "-p", "-t", "proof") }
	attach := func(pane string) {
		tmux("kill-session", "-t", "proof")
		cmd := shellQuote(herdr) + " --session agent-net agent attach " + shellQuote(pane) + " --takeover"
		tmux("new-session", "-d", "-x", fmt.Sprint(width), "-y", fmt.Sprint(height), "-s", "proof", cmd)
	}
	threadA := start()
	turn(threadA, "ALPHA conversation")
	plan := d.codexViewPlan(codex, protocol.StartedSession{NativeID: threadA})
	opened := d.openInHerdr("alpha", "alpha", plan)
	if !opened.OpenedHerdr {
		t.Fatalf("open alpha: %+v", opened)
	}
	attach(opened.HerdrPane)
	waitFor(t, "alpha viewer", 30*time.Second, func() bool { return strings.Contains(screen(), "ALPHA conversation") })
	writeTakeoverProof(t, width, height, "codex-open-alpha", "open thread A", "the viewer shows ALPHA", screen())
	threadB := start()
	turn(threadB, "BRAVO conversation")
	waitFor(t, "bravo reaches old viewer", 30*time.Second, func() bool { return strings.Contains(screen(), "BRAVO conversation") })
	writeTakeoverProof(t, width, height, "codex-created-bravo", "create thread B while A is open", "the affected viewer shows BRAVO", screen())
	opened = d.openInHerdr("alpha", "alpha", plan)
	if !opened.OpenedHerdr {
		t.Fatalf("reopen alpha: %+v", opened)
	}
	attach(opened.HerdrPane)
	waitFor(t, "reopened alpha viewer", 30*time.Second, func() bool {
		return strings.Contains(screen(), "ALPHA conversation") && !strings.Contains(screen(), "BRAVO conversation")
	})
	writeTakeoverProof(t, width, height, "codex-reenter-alpha", "enter thread A again", "the new viewer shows ALPHA", screen())
}

func codexProofDaemon(t *testing.T, codexHome, herdr string) *Daemon {
	t.Helper()
	d := ctoStateDaemon(t)
	d.cfg = Config{CodexHome: codexHome, HarnessPaths: map[string]string{"herdr": herdr}}
	return d
}

func TestCodexProofDaemonHandlesUserMessage(t *testing.T) {
	d := codexProofDaemon(t, t.TempDir(), "herdr")
	newCodexAdapter(d).onNote("item/started", json.RawMessage(`{"threadId":"thread-a","item":{"type":"userMessage","content":[{"text":"hello"}]}}`))
}

func TestCodexProofScriptCopiesHerdr(t *testing.T) {
	bin := t.TempDir()
	tmp := t.TempDir()
	out := t.TempDir()
	for _, name := range []string{"codex", "herdr", "tmux"} {
		writeExecutable(t, filepath.Join(bin, name), "#!/bin/sh\nexit 0\n")
	}
	writeExecutable(t, filepath.Join(bin, "go"), `#!/bin/sh
[ "$AGENT_NET_HERDR_BIN" != "$ORIGINAL_HERDR" ] || exit 1
case "$AGENT_NET_HERDR_BIN" in "$TMPDIR"/*) ;; *) exit 2 ;; esac
[ -x "$AGENT_NET_HERDR_BIN" ] || exit 3
cmp "$ORIGINAL_HERDR" "$AGENT_NET_HERDR_BIN" || exit 4
printf '%s' "$AGENT_NET_HERDR_BIN" > "$AGENT_NET_PROOF_DIR/copied-herdr"
printf 'frame\n' > "$AGENT_NET_PROOF_DIR/herdr-takeover-codex-test.txt"
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", tmp)
	t.Setenv("GOTMPDIR", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv("ORIGINAL_HERDR", filepath.Join(bin, "herdr"))
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "codex-view-proof.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := exec.Command(script, out).CombinedOutput(); err != nil {
		t.Fatalf("proof script: %v\n%s", err, data)
	}
	copyPath, err := os.ReadFile(filepath.Join(out, "copied-herdr"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(copyPath)); !os.IsNotExist(err) {
		t.Fatalf("temporary herdr copy remains: %v", err)
	}
}
