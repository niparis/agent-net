package daemon

import (
	"context"
	"log"
	"time"

	"encoding/json"
	"github.com/niparis/agent-net/internal/claudesettings"
	"github.com/niparis/agent-net/internal/protocol"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestClaudeCTOBackgroundAndResume(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	model, claudeHarness := "opus", "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &claudeHarness, Model: &model})
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	h := claudeCTOHarness{}
	result, err := h.send(ctx, n.d, "first")
	if err != nil {
		t.Fatal(err)
	}
	id := result.(map[string]string)["session_id"]
	rec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	if id != rec.Session || argValue(rec.Args, "--model") != "opus" || argValue(rec.Args, "--resume") != "" {
		t.Fatalf("first: %+v %q", rec, id)
	}
	settingsEnv, _ := rec.Settings["env"].(map[string]any)
	if settingsEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "0" || rec.Env["CLAUDE_CODE_DISABLE_MOUSE"] != "0" || rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "" {
		t.Fatalf("mouse tracking must stay on: settings %v session %v command %v", settingsEnv, rec.Env, rec.CommandEnv)
	}
	if settingsEnv[claudesettings.AutoUpdateKey] != claudesettings.AutoUpdateOff || rec.Env[claudesettings.AutoUpdateKey] != claudesettings.AutoUpdateOff || rec.CommandEnv[claudesettings.AutoUpdateKey] != claudesettings.AutoUpdateOff {
		t.Fatalf("the CTO must not run its own updater: settings %v session %v command %v", settingsEnv, rec.Env, rec.CommandEnv)
	}
	transcriptDir := filepath.Join(filepath.Dir(n.sessions), "projects", "fake")
	if err := os.MkdirAll(transcriptDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(transcriptDir, id+".jsonl"), []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"reply"}]}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	events, err := h.events(ctx, n.d, 0)
	if err != nil || len(events.Messages) != 1 || !strings.Contains(string(events.Messages[0]), "reply") {
		t.Fatalf("events: %+v %v", events, err)
	}
	stopClaudeCTO(n.d)
	if _, err := h.send(ctx, n.d, "second"); err != nil {
		t.Fatal(err)
	}
	rec = readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	if rec.Session != id || argValue(rec.Args, "--resume") != id {
		t.Fatalf("resume: %+v", rec)
	}
}

// The wheel scrolls the CTO's long replies only while the session itself has
// mouse tracking on. Claude Code takes CLAUDE_CODE_DISABLE_MOUSE from the
// settings env and from the environment of its background service, never from
// the command that starts the job or from the attach client. A service that
// something else started with the variable set (the daemon's own environment
// stands in for it here) must not turn the wheel off for the CTO.
func TestClaudeCTOKeepsMouseTrackingOnWhenTheServiceHasItOff(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_DISABLE_MOUSE", "1")
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	if _, err := (claudeCTOHarness{}).send(ctx, n.d, "hello"); err != nil {
		t.Fatal(err)
	}
	rec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	settingsEnv, _ := rec.Settings["env"].(map[string]any)
	if settingsEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "0" {
		t.Fatalf("the CTO's settings must turn mouse tracking on: %v", settingsEnv)
	}
	if rec.Env["CLAUDE_CODE_DISABLE_MOUSE"] != "0" {
		t.Fatalf("the CTO session's own mouse setting = %q, want 0", rec.Env["CLAUDE_CODE_DISABLE_MOUSE"])
	}
	if rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "" {
		t.Fatalf("the launch command must not pass the variable on to Claude's service: %q", rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"])
	}
}

func TestClaudeCTOPrivateToolsAndSession(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	if _, err := (claudeCTOHarness{}).send(ctx, n.d, "hello"); err != nil {
		t.Fatal(err)
	}
	rec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	if rec.MCPClient != "cto-mcp" {
		t.Fatalf("CTO MCP client = %q, want private cto-mcp", rec.MCPClient)
	}

	strict := false
	for _, a := range rec.Args {
		if a == "--strict-mcp-config" {
			strict = true
		}
	}
	var conf struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if !strict || json.Unmarshal([]byte(argValue(rec.Args, "--mcp-config")), &conf) != nil || len(conf.Servers) != 1 {
		t.Fatalf("private config: %v", rec.Args)
	}
	server := conf.Servers["agent-net-cto"]
	if server.Command != n.d.cfg.Exe || len(server.Args) != 1 || server.Args[0] != "cto-mcp" {
		t.Fatalf("server: %+v", server)
	}
	if !n.d.isCTOPeer(rec.ChildPid) || n.d.isCTOPeer(os.Getpid()) {
		t.Fatal("wrong process tree accepted")
	}
	if !n.d.insideSession(rec.ChildPid) {
		t.Fatal("CTO child passed owner gate")
	}
	eventually(t, "Claude adapter discovery", func() bool { sf, ok := findFakeClaudeBg(n.sessions, rec.ID); return ok && sf.SessionID == rec.Session })
	n.d.SetSessions("claude", []protocol.SessionInfo{{NativeID: rec.Session, PID: rec.Pid, Cwd: rec.Cwd}})
	n.d.mu.Lock()
	_, registered := n.d.sessions[key("claude", rec.Session)]
	n.d.mu.Unlock()
	if registered {
		t.Fatal("private CTO registered as network session")
	}
}

// stopClaudeCTO ends the CTO's Claude job, as the owner's stop does.
func stopClaudeCTO(d *Daemon) {
	d.cto.mu.Lock()
	stop := d.detachClaudeCTOLocked("requested")
	d.cto.mu.Unlock()
	stop.run()
}

// claudeCTOConfig gives a node a fake claude for its CTO, with a transcript so
// the CTO timeline shows what it was told. It sets the test's environment, so
// call it before t.Parallel.
func claudeCTOConfig(t *testing.T) func(*Config) {
	sessions, _ := useFakeClaude(t)
	t.Setenv(envFakeClaudeTranscribe, "1")
	return func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, &fsClaudeAdapter{dir: sessions})
		c.HarnessPaths = map[string]string{"claude": os.Args[0]}
	}
}

func TestCTOHarnessConversations(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	sessions, _ := useFakeClaude(t)
	f := startFakeShared(t)
	f.autoTurn = true
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, &fsClaudeAdapter{dir: sessions})
		c.HarnessPaths = map[string]string{"claude": os.Args[0]}
		codexCTOConfig(f)(c)
	}})
	cli := cliClient(t, n)
	model, harness := "gpt-fake", "codex"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Model: &model, Harness: &harness})
	first := ctoSendID(t, cli, "open one")
	networkID := n.d.ctoSessionID()
	if networkID == "" || first == "" {
		t.Fatalf("CTO has no network identity or conversation: %q %q", networkID, first)
	}
	model, harness = "opus", "claude"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Model: &model, Harness: &harness})
	second := ctoSendID(t, cli, "claude one")
	if n.d.ctoSessionID() != networkID {
		t.Fatal("harness switch changed CTO network identity")
	}
	if second == "" || first == second {
		t.Fatalf("sessions: %q %q", first, second)
	}
	oldPID := n.d.activeClaudeCTOPID()
	model, harness = "gpt-fake", "codex"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Model: &model, Harness: &harness})
	eventually(t, "the old Claude stopped after the switch", func() bool { return !n.d.isCTOPeer(oldPID) })
	again := ctoSendID(t, cli, "open two")
	if again == first || again == "" {
		t.Fatalf("a switch starts the target harness fresh, got %q, want not %q", again, first)
	}
	instructions, _ := sharedThreadParams(f, again)["developerInstructions"].(string)
	if !strings.Contains(instructions, ctoCharterHead) {
		t.Fatalf("the fresh conversation lacks its charter and gateway notes: %q", instructions)
	}
	if next := ctoSendID(t, cli, "open three"); next != again {
		t.Fatalf("the same harness lost its conversation: %q, want %q", next, again)
	}
	model, harness = "opus", "claude"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Model: &model, Harness: &harness})
	if third := ctoSendID(t, cli, "claude two"); third == second || third == "" {
		t.Fatalf("a switch back to Claude starts it fresh, got %q, want not %q", third, second)
	}
	n.restart()
	cli = cliClient(t, n)
	if after := ctoSendID(t, cli, "after restart"); after == "" {
		t.Fatal("the Claude CTO has no conversation after the daemon restart")
	}
	if n.d.ctoSessionID() != networkID {
		t.Fatal("restart changed CTO network identity")
	}

	cli.mustCall("cto_new", nil)
	fresh := ctoSendID(t, cli, "claude fresh")
	if fresh == "" {
		t.Fatal("the new Claude conversation has no id")
	}
}

func TestClaudeCTOStopIgnored(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv(envFakeStopIgnored, "1")
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	if _, err := (claudeCTOHarness{}).send(ctx, n.d, "hello"); err != nil {
		t.Fatal(err)
	}
	rec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	stopClaudeCTO(n.d)
	eventually(t, "stopped Claude process", func() bool { _, alive := procToken(rec.Pid); return !alive })
}

// `claude stop` returns before the job's process is gone. A job that is still
// writing its transcript gets time to end by itself before it is killed.
func TestClaudeCTOStopLetsASlowJobFinish(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv(envFakeStopIgnored, "1")
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	wrote := filepath.Join(t.TempDir(), "wrote")
	// Its own process group, as a Claude job has.
	job := exec.Command("sh", "-c", `sleep 0.5; : > "$1"`, "sh", wrote)
	job.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := job.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- job.Wait() }()

	n.d.stopClaudeCTOJob("slow-job", job.Process.Pid, "requested")

	if err := <-ended; err != nil {
		t.Errorf("the job was killed: %v", err)
	}
	if _, err := os.Stat(wrote); err != nil {
		t.Errorf("the job did not finish its write: %v", err)
	}
}

func TestClaudeCTORequiresItsOwnSessionFile(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(t.TempDir(), "cto", "claude")
	pid := os.Getpid()
	file := filepath.Join(dir, strconv.Itoa(pid)+".json")
	write := func(cwd, name string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": "native", "jobId": "job", "kind": "bg", "cwd": cwd, "name": name, "startedAt": time.Now().UnixMilli()})
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(private, 0700); err != nil {
		t.Fatal(err)
	}
	write(t.TempDir(), "agent-net-cto")
	if _, ok := findRoleClaudeBg(dir, private, ctoClaudeJobName, "job"); ok {
		t.Fatal("accepted another working directory")
	}
	write(private, "worker")
	if _, ok := findRoleClaudeBg(dir, private, ctoClaudeJobName, "job"); ok {
		t.Fatal("accepted another session name")
	}
	write(private, "agent-net-cto")
	if _, ok := findRoleClaudeBg(dir, private, ctoClaudeJobName, "job"); !ok {
		t.Fatal("rejected CTO session")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := findRoleClaudeBg(dir, link, ctoClaudeJobName, "job"); !ok {
		t.Fatal("rejected symlinked state directory")
	}
}

func TestCTOEnterClaude(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	sessions, _ := useFakeClaude(t)
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.HarnessPaths = map[string]string{"claude": os.Args[0]}
	}})
	cli := cliClient(t, n)
	harness := "claude"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	var plan protocol.EnterPlan
	if err := json.Unmarshal(cli.mustCall("cto_enter", nil), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Argv) != 3 || plan.Argv[1] != "attach" || plan.Argv[2] != n.d.claudeCTOJobID {
		t.Fatalf("plan: %+v", plan)
	}
	if _, set := plan.Env["CLAUDE_CODE_DISABLE_MOUSE"]; set {
		t.Fatalf("the CTO's attach must not touch mouse tracking: %v", plan.Env)
	}
	if plan.Env[claudesettings.AutoUpdateKey] != claudesettings.AutoUpdateOff {
		t.Fatalf("the CTO's attach must disable Claude's own updater: %v", plan.Env)
	}
	cfgPath := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Projects map[string]struct {
			Accepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	dir := filepath.Join(n.cfg.StateDir, "cto", "claude")
	if json.Unmarshal(raw, &cfg) != nil || !cfg.Projects[dir].Accepted {
		t.Fatalf("CTO trust: %s", raw)
	}
	first := plan.Argv[2]
	if err := json.Unmarshal(cli.mustCall("cto_enter", nil), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Argv) != 3 || plan.Argv[2] != first {
		t.Fatalf("existing session plan: %+v", plan)
	}
}

func TestClaudeCTOStartupError(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\necho 'unknown option --bg' >&2; echo 'token=topsecretvalue' >&2; echo 'third line' >&2; exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{StateDir: dir, HarnessPaths: map[string]string{"claude": bin}}}
	_, _, err := d.ensureClaudeCTO(context.Background(), "", "opus")
	if err == nil || !strings.Contains(err.Error(), "unknown option --bg") || !strings.Contains(err.Error(), "[REDACTED]") || strings.Contains(err.Error(), "topsecretvalue") || strings.Contains(err.Error(), "third line") {
		t.Fatalf("startup error: %v", err)
	}
}

func TestClaudeCTOTrustPromptError(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	script := `#!/bin/sh
if [ "$1" = --help ]; then echo '--bg --strict-mcp-config --tools'; elif [ "$1" = --version ]; then echo 2.1.316; else echo 'Accessing workspace'; echo 'Is this a project you created or one you trust?'; exit 1; fi
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{StateDir: dir, HarnessPaths: map[string]string{"claude": bin}}}
	_, _, err := d.ensureClaudeCTO(context.Background(), "", "opus")
	want := "Claude Code does not trust " + filepath.Join(dir, "cto", "claude")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func TestClaudeCTOAdoptionRestartHello(t *testing.T) {
	for _, mode := range []string{"startup", "late", "ended"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
			g := startGateway(t, t.TempDir(), "")
			n := startClaudeNode(t, g, shortSet)
			ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
			defer cancel()
			if _, err := (claudeCTOHarness{}).send(ctx, n.d, "hello"); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(n.cfg.StateDir, "cto", "claude")
			marker := filepath.Join(dir, "fake-cto-hello.json")
			eventually(t, "initial CTO hello", func() bool { _, err := os.Stat(marker); return err == nil })
			pid, ref := n.d.activeClaudeCTOPID(), n.d.activeClaudeCTOJobID()
			n.d.cfg.testStopCTOOnExit = false
			n.d.Stop()
			os.Remove(marker)
			sessionPath := filepath.Join(n.sessions, strconv.Itoa(pid)+".json")
			raw, err := os.ReadFile(sessionPath)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "late" {
				if err := os.Remove(sessionPath); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "ended" {
				if err := os.WriteFile(filepath.Join(filepath.Dir(n.sessions), "jobs", ref, "state.json"), []byte(`{"state":"stopped"}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			d, err := New(n.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			n.d = d
			t.Cleanup(func() {
				// End the surviving fake job even in the ended-state case.
				d.cto.mu.Lock()
				d.claudeCTOJobID = ref
				d.cto.mu.Unlock()
				stopClaudeCTO(d)
				d.Stop()
			})
			if mode == "startup" && !d.isCTOPeer(pid) {
				t.Fatal("startup did not adopt live job")
			}
			if mode == "late" {
				if err := os.WriteFile(sessionPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// The fake CTO records every hello answer. In late mode the MCP
			// child can reconnect before the session file is back, so its first
			// answer is the rejection; the retry after adoption succeeds. Wait
			// for the answer this mode expects, not just for a file to appear.
			var response []byte
			var reply struct {
				Error json.RawMessage `json:"error"`
			}
			eventually(t, "reconnected CTO hello", func() bool {
				raw, err := os.ReadFile(marker)
				if err != nil {
					return false
				}
				var r struct {
					Error json.RawMessage `json:"error"`
				}
				if json.Unmarshal(raw, &r) != nil {
					return false
				}
				rejected := len(r.Error) != 0 && string(r.Error) != "null"
				if (mode == "ended") != rejected {
					return false
				}
				response, reply = raw, r
				return true
			})
			if mode == "ended" {
				if len(reply.Error) == 0 || string(reply.Error) == "null" || d.activeClaudeCTOPID() != 0 {
					t.Fatalf("ended job adopted: %s", response)
				}
			} else {
				if len(reply.Error) != 0 && string(reply.Error) != "null" {
					t.Fatalf("hello failed: %s", response)
				}
				eventually(t, "discovery to list the CTO", d.ctoRunning)
				if !d.isCTOPeer(pid) || !d.IsClaudeCTOJob(ref) {
					t.Fatal("CTO is not the same job after reconnect")
				}
			}
		})
	}
}

func TestClaudeCTOStartupAdoptsWithoutGatewayOrHello(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	if _, err := (claudeCTOHarness{}).send(ctx, n.d, "hello"); err != nil {
		t.Fatal(err)
	}
	pid, ref := n.d.activeClaudeCTOPID(), n.d.activeClaudeCTOJobID()
	n.d.cfg.testStopCTOOnExit = false
	n.d.Stop()
	g.stop()
	cfg := n.cfg
	// The existing MCP child retries the old socket. It cannot reach this daemon.
	cfg.SocketPath = filepath.Join(shortDir(t), "offline.sock")
	logs := &logBuf{}
	cfg.Logger = log.New(logs, "", 0)
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.cto.mu.Lock()
		d.claudeCTOJobID = ref
		d.cto.mu.Unlock()
		stopClaudeCTO(d)
		d.Stop()
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.Connected() {
		t.Fatal("unexpected gateway connection")
	}
	if !d.isCTOPeer(pid) {
		t.Fatal("the live CTO is refused without gateway or hello")
	}
	eventually(t, "the adoption log", func() bool { return len(logs.lines("cto.start harness=claude mode=adopted")) == 1 })
}

// Discovery that waited for a start runs as soon as the start lets go. The job
// it sees is the one the daemon started, so the log names one start.
func TestClaudeCTOStartIsLoggedOnceWhenDiscoveryRunsAtOnce(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	logs := &logBuf{}
	n := startClaudeNodeWith(t, g, shortSet, func(c *Config) { c.Logger = log.New(logs, "", 0) })
	d := n.d
	d.cfg.testClaudeCTOStarted = func(sf claudeSessionFile) {
		d.SetSessions("claude", ctoDiscovered(d, sf.PID, sf.SessionID))
	}
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	if _, _, err := d.ensureClaudeCTO(ctx, "", "opus"); err != nil {
		t.Fatal(err)
	}
	if got := logs.lines("cto.start harness=claude"); len(got) != 1 || !strings.Contains(got[0], "mode=started") {
		t.Fatalf("start lines = %q, want one started line", got)
	}
}

// The CTO's agent_message_send is allowed in its launch settings, so Claude
// Code's auto-mode check does not block it. That is the only allow entry.
func TestClaudeCTOAllowsOnlyItsMessageTool(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	if _, err := (claudeCTOHarness{}).send(ctx, n.d, "hello"); err != nil {
		t.Fatal(err)
	}
	rec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	permissions, ok := rec.Settings["permissions"].(map[string]any)
	if !ok || len(permissions) != 1 {
		t.Fatalf("CTO permissions = %v, want only an allow list", rec.Settings["permissions"])
	}
	allow, ok := permissions["allow"].([]any)
	if !ok || len(allow) != 1 || allow[0] != "mcp__agent-net-cto__agent_message_send" {
		t.Fatalf("CTO allow = %v, want only mcp__agent-net-cto__agent_message_send", permissions["allow"])
	}
}

// The Claude adapter asks this to recognise the CTO's conversation: that job
// runs at the cto agent level and compacts past the owner's open attach client.
func TestClaudeCTOJobIdentity(t *testing.T) {
	d := &Daemon{}
	if d.IsClaudeCTOJob("job-cto") {
		t.Fatal("an unbound daemon claims a CTO job")
	}
	d.claudeCTOJobID = "job-cto"
	if !d.IsClaudeCTOJob("job-cto") {
		t.Fatal("the bound CTO job is not recognised")
	}
	for _, job := range []string{"", "job-other"} {
		if d.IsClaudeCTOJob(job) {
			t.Fatalf("%q recognised as the CTO job", job)
		}
	}
}
