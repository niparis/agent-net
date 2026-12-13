package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// startCodexCTONode is a node whose CTO can run on the fake Codex app server
// and the fake OpenCode server. Each extra changes the config after that.
func startCodexCTONode(t *testing.T, extra ...func(*Config)) (*node, *logBuf) {
	t.Helper()
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv(envFakeCodex, "1")
	logs := &logBuf{}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour, logger: log.New(logs, "", 0), cfg: func(c *Config) {
		c.HarnessPaths = map[string]string{"codex": os.Args[0], "opencode": os.Args[0]}
		c.testNoDeliveryConfirm = false
		c.deliveryConfirmWait = scaled(300 * time.Millisecond)
		// The model catalog answer the fake app server cannot give on stdio.
		c.ListModels = func(_ context.Context, name string) ([]string, error) {
			switch name {
			case "codex":
				return []string{"gpt-fake"}, nil
			case "opencode":
				return []string{"fake/m1"}, nil
			}
			return nil, nil
		}
		for _, change := range extra {
			change(c)
		}
	}})
	return n, logs
}

// codexCTODir is where the CTO's private Codex app server runs, and where the
// fake records what it was asked.
func codexCTODir(n *node) string { return filepath.Join(n.d.cfg.StateDir, "cto", "codex") }

func setCTOHarness(t *testing.T, cli *localClient, harness, model string) {
	t.Helper()
	cli.mustCall(protocol.OpCTOSettings, protocol.CTOSettingsRequest{Harness: &harness, Model: &model})
}

func ctoSendID(t *testing.T, cli *localClient, text string) string {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal(cli.mustCall(protocol.OpCTOSend, map[string]string{"text": text}), &out); err != nil {
		t.Fatal(err)
	}
	return out["session_id"]
}

// The CTO's Codex thread and private app server take their settings from
// ctoRoleSpec through the helpers every role's Codex thread uses (decision
// 0203), with the values the CTO-only code set before. The app server and a
// shared-server thread of the cto profile name one and the same MCP server.
func TestCTOCodexConfigComesFromTheRoleSpec(t *testing.T) {
	ctx := context.Background()
	d := &Daemon{cfg: Config{Exe: "/bin/agent-net", SocketPath: "/run/agent-net.sock", StateDir: t.TempDir(), CodexHome: t.TempDir()}}
	dir := d.codexCTODir()
	server := d.ctoCodexServer()
	if server.Dir != dir {
		t.Fatalf("CTO Codex server folder %q, want %q", server.Dir, dir)
	}
	got := codexRoleThreadParams(server.Spec(ctx), server.Dir, "gpt-fake:high")
	want := map[string]any{"cwd": dir, "approvalPolicy": "never", "sandbox": "danger-full-access", "developerInstructions": d.ctoSystemPrompt(ctx),
		"model": "gpt-fake", "config": map[string]any{"model_reasoning_effort": "high"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CTO thread params %v, want %v", got, want)
	}

	wantArgs := []string{"app-server", "--listen", "ws://127.0.0.1:1", "--ws-auth", "capability-token", "--ws-token-file", "/tok",
		"-c", `mcp_servers.agent-net-cto.args=["cto-mcp"]`,
		"-c", `mcp_servers.agent-net-cto.command="/bin/agent-net"`,
		"-c", `mcp_servers.agent-net-cto.default_tools_approval_mode="approve"`,
		"-c", `mcp_servers.agent-net-cto.env={AGENT_NET_CTO="1",AGENT_NET_SOCKET="/run/agent-net.sock"}`}
	if args := d.codexRoleArgs(server.Spec(ctx), "127.0.0.1:1", "/tok"); !slices.Equal(args, wantArgs) {
		t.Fatalf("app server args %q\nwant %q", args, wantArgs)
	}
	params := map[string]any{}
	cfg := d.codexOwnerRolePolicy(ctx, protocol.StartedSession{MCPProfile: string(toolcatalog.RoleCTO), FullPower: true}, params)
	servers, _ := cfg["mcp_servers"].(map[string]any)
	if !reflect.DeepEqual(servers[ctoCodexMCP], d.ctoProfileCodexMCP()) {
		t.Fatalf("shared thread server %v, want %v", servers[ctoCodexMCP], d.ctoProfileCodexMCP())
	}
	if params["approvalPolicy"] != "never" || params["sandbox"] != "danger-full-access" {
		t.Fatalf("shared thread policy %v", params)
	}
}

// The CTO on Codex runs in its own app server, with the cto-mcp role server,
// full access and no approval prompts. Its tools are allowed from that
// server's process tree, its messages are confirmed by the user message item,
// and its timeline reads the thread.
func TestCTOCodexHarnessRunsOnPrivateAppServer(t *testing.T) {
	n, logs := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake:high")
	thread := ctoSendID(t, cli, "hello codex")
	if thread == "" {
		t.Fatal("no thread")
	}
	dir := codexCTODir(n)
	rec := readCodex(t, dir, func(r fakeCodexRecord) bool { return len(r.Turns) == 1 && r.Thread != nil })
	args := strings.Join(rec.Args, " ")
	for _, want := range []string{"app-server", "--ws-auth capability-token", `mcp_servers.agent-net-cto.args=["cto-mcp"]`, `mcp_servers.agent-net-cto.default_tools_approval_mode="approve"`} {
		if !strings.Contains(args, want) {
			t.Errorf("app server args %q lack %q", args, want)
		}
	}
	th := rec.Thread
	if th["approvalPolicy"] != "never" || th["sandbox"] != "danger-full-access" || th["cwd"] != dir || th["model"] != "gpt-fake" {
		t.Fatalf("thread/start %v", th)
	}
	if cfg, _ := th["config"].(map[string]any); cfg["model_reasoning_effort"] != "high" {
		t.Fatalf("effort: %v", th["config"])
	}
	if dev, _ := th["developerInstructions"].(string); !strings.HasPrefix(dev, "You are the CTO") {
		t.Fatalf("developer instructions: %q", dev)
	}
	turn := rec.TurnParams[0]
	if turn["clientUserMessageId"] == "" || !strings.Contains(rec.Turns[0], "hello codex") {
		t.Fatalf("queued turn %v", turn)
	}
	// The CTO's own skill comes from the cto node's folder, as on the other
	// harnesses: Codex takes it as an extra skill root.
	rec = readCodex(t, dir, func(r fakeCodexRecord) bool { return len(r.SkillRoots) == 1 })
	if _, err := os.Stat(filepath.Join(rec.SkillRoots[0], ctoskill.Name, "SKILL.md")); err != nil {
		t.Fatalf("the CTO skill is not in the Codex skill root: %v", err)
	}
	if !n.d.isCTOPeer(rec.ChildPid) {
		t.Fatal("a child of the CTO's app server is not a CTO peer")
	}
	eventually(t, "the delivery is confirmed", func() bool { return strings.Contains(logs.String(), "cto.delivery_confirmed") })
	eventually(t, "the timeline shows the turn", func() bool {
		var ev protocol.CTOEvents
		if json.Unmarshal(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0}), &ev) != nil {
			return false
		}
		var texts []string
		for _, raw := range ev.Messages {
			var m struct{ Type, Text string }
			json.Unmarshal(raw, &m)
			texts = append(texts, m.Type+":"+m.Text)
		}
		joined := strings.Join(texts, "|")
		return strings.Contains(joined, "user:hello codex") && strings.Contains(joined, "assistant:codex done")
	})
	if again := ctoSendID(t, cli, "second"); again != thread {
		t.Fatalf("second send opened thread %s, want %s", again, thread)
	}
	cli.mustCall(protocol.OpCTONew, nil)
	if fresh := ctoSendID(t, cli, "fresh"); fresh == thread || fresh == "" {
		t.Fatalf("cto_new kept thread %s", fresh)
	}
}

// Enter on a Codex CTO opens its thread on the private app server, with the
// token in the environment and not on the command line.
func TestCTOCodexEnterPlan(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	var plan protocol.EnterPlan
	if err := json.Unmarshal(cli.mustCall(protocol.OpCTOEnter, nil), &plan); err != nil {
		t.Fatal(err)
	}
	thread, err := n.d.ctoConversation("codex")
	if err != nil || thread == "" {
		t.Fatalf("thread %q %v", thread, err)
	}
	if len(plan.Argv) < 6 || plan.Argv[1] != "resume" || plan.Argv[2] != thread || plan.Argv[3] != "--remote" ||
		!strings.HasPrefix(plan.Argv[4], "ws://127.0.0.1:") || !slices.Contains(plan.Argv, "--remote-auth-token-env") {
		t.Fatalf("plan %v", plan.Argv)
	}
	if plan.Env["AGENT_NET_CODEX_TOKEN"] == "" || strings.Contains(strings.Join(plan.Argv, " "), plan.Env["AGENT_NET_CODEX_TOKEN"]) {
		t.Fatalf("token: %v %v", plan.Env, plan.Argv)
	}
	if plan.Dir != codexCTODir(n) {
		t.Fatalf("dir %q", plan.Dir)
	}
}

// A switch to Codex starts a fresh thread with the start block, a switch back
// to OpenCode starts a fresh conversation, and the Codex app server stops.
func TestCTOCodexSwitchEachWay(t *testing.T) {
	withFakeOpenCodeRouteSets(t, func(t *testing.T) {
		n, _ := startCodexCTONode(t)
		cli := cliClient(t, n)
		setCTOHarness(t, cli, "opencode", "fake/m1")
		openID := ctoSendID(t, cli, "open one")

		setCTOHarness(t, cli, "codex", "gpt-fake")
		thread := ctoSendID(t, cli, "codex one")
		if thread == "" || thread == openID {
			t.Fatalf("a switch to Codex starts a fresh thread, got %q, want not %q", thread, openID)
		}
		dir := codexCTODir(n)
		readCodex(t, dir, func(r fakeCodexRecord) bool { return len(r.Turns) == 1 })
		instructions := readCodex(t, dir, func(fakeCodexRecord) bool { return true }).Thread["developerInstructions"].(string)
		if !strings.Contains(instructions, ctoCharterHead) {
			t.Fatalf("the new Codex thread lacks its charter: %q", instructions)
		}

		setCTOHarness(t, cli, "opencode", "fake/m1")
		if again := ctoSendID(t, cli, "open two"); again == openID || again == "" {
			t.Fatalf("a switch back to OpenCode starts it fresh, got %q, want not %q", again, openID)
		}
		if rec := readCodex(t, dir, func(r fakeCodexRecord) bool { return r.ChildPid != 0 }); n.d.isCTOPeer(rec.ChildPid) {
			t.Fatal("the Codex app server keeps CTO access after the switch")
		}
		setCTOHarness(t, cli, "codex", "gpt-fake")
		if again := ctoSendID(t, cli, "codex three"); again == thread || again == "" {
			t.Fatalf("a switch back to Codex starts it fresh, got %q, want not %q", again, thread)
		}
	})
}

// A switch to Codex with no model named takes the Codex harness's own default,
// not the model or provider of the harness it left, and records that effective
// entry first in cto.models (decision 0162).
func TestCTOSwitchToCodexWithoutModelUsesTheCodexDefault(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "opencode", "fake/m1")
	codex := "codex"
	empty := ""
	var out protocol.CTOSettings
	if err := json.Unmarshal(cli.mustCall(protocol.OpCTOSettings, protocol.CTOSettingsRequest{Harness: &codex, Model: &empty}), &out); err != nil {
		t.Fatal(err)
	}
	if out.Harness != "codex" || out.Model != "gpt-fake" || out.CodexModel != "gpt-fake" {
		t.Fatalf("switch settings: %+v", out)
	}
	if len(out.Models) == 0 || out.Models[0].Harness != "codex" || out.Models[0].Provider != "openai" || out.Models[0].Model != "gpt-fake" {
		t.Fatalf("switch list: %+v", out.Models)
	}
	if got := n.d.SettingsSnapshot().String("cto.models", settings.Where{}); !strings.Contains(got, "codex · openai · gpt-fake") {
		t.Fatalf("cto.models setting: %q", got)
	}
}

// A harness switch writes the entry the CTO runs to the cto.models setting, so
// the owner's Settings names the CTO that runs now (decision 0162). The check
// reads the setting back from the daemon, the way Settings does.
func TestCTOSwitchWritesTheRunningEntryToTheSetting(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "opencode", "fake/m1")
	setCTOHarness(t, cli, "codex", "gpt-fake")
	if got := n.d.SettingsSnapshot().String("cto.models", settings.Where{}); !strings.Contains(got, "codex · openai · gpt-fake") {
		t.Fatalf("cto.models after the switch: %q", got)
	}
}

// Clearing the model of the harness the CTO already runs leaves it empty. Only
// a harness switch takes the harness's default.
func TestCTOClearingTheModelKeepsItEmptyOnTheSameHarness(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	empty := ""
	var out protocol.CTOSettings
	if err := json.Unmarshal(cli.mustCall(protocol.OpCTOSettings, protocol.CTOSettingsRequest{Model: &empty}), &out); err != nil {
		t.Fatal(err)
	}
	if out.Harness != "codex" || out.Model != "" {
		t.Fatalf("settings after clearing the model: %+v", out)
	}
	if len(out.Models) == 0 || out.Models[0].Model != "" {
		t.Fatalf("model list after clearing the model: %+v", out.Models)
	}
}

// When the model catalog gives no Codex default, the model the app server
// reports on thread/start fills the record and the owner's screen, so neither
// shows an empty model.
func TestCTOCodexReportsItsModelWhenNoCatalogAnswer(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv(envFakeCodex, "1")
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) {
		c.HarnessPaths = map[string]string{"codex": os.Args[0], "opencode": os.Args[0]}
		c.ListModels = func(_ context.Context, name string) ([]string, error) {
			if name == "codex" {
				return nil, errors.New("no model catalog")
			}
			return []string{"fake/m1"}, nil
		}
	}})
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "opencode", "fake/m1")
	codex, empty := "codex", ""
	if _, err := cli.call(protocol.OpCTOSettings, protocol.CTOSettingsRequest{Harness: &codex, Model: &empty}); err != nil {
		t.Fatal(err)
	}
	ctoSendID(t, cli, "hello codex")
	var out protocol.CTOSettings
	if err := json.Unmarshal(cli.mustCall(protocol.OpCTOSettings, nil), &out); err != nil {
		t.Fatal(err)
	}
	if out.Model != "fake-model" || out.CodexModel != "fake-model" {
		t.Fatalf("settings after the Codex start: %+v", out)
	}
	if len(out.Models) == 0 || out.Models[0].Harness != "codex" || out.Models[0].Model != "fake-model" {
		t.Fatalf("model list after the Codex start: %+v", out.Models)
	}
	if got := n.d.SettingsSnapshot().String("cto.models", settings.Where{}); !strings.Contains(got, "fake-model") {
		t.Fatalf("cto.models setting after the Codex start: %q", got)
	}
	var events protocol.CTOEvents
	if err := json.Unmarshal(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0}), &events); err != nil {
		t.Fatal(err)
	}
	if events.Model != "fake-model" {
		t.Fatalf("timeline model = %q, want fake-model", events.Model)
	}
}

// A message the owner sends to a stopped CTO starts it and clears the stored
// owner-stop fact, so the next read is live again.
func TestMessageToStoppedCodexCTOClearsTheStop(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	ctoSendID(t, cli, "hello codex")
	eventually(t, "the live timeline shows the turn", func() bool {
		return strings.Contains(string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0})), "hello codex")
	})
	if _, err := n.d.stopCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stopped, err := n.d.ctoStoppedByOwner(); err != nil || !stopped {
		t.Fatalf("the owner stop is not stored: stopped=%t err=%v", stopped, err)
	}
	ctoSendID(t, cli, "hello codex again")
	eventually(t, "the message started the CTO and cleared the stop", func() bool {
		stopped, err := n.d.ctoStoppedByOwner()
		return err == nil && !stopped
	})
}

// Enter on the CTO's session row opens the Codex plan on this machine, not a
// Claude view, and keeps the app server's token on this machine for a client
// that comes through the gateway.
func TestCTOCodexSessionEnterKeepsTokenLocal(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	// The first start registers the CTO's network session.
	cli.mustCall(protocol.OpCTOEnter, nil)
	var local protocol.EnterPlan
	if err := json.Unmarshal(cli.mustCall("session_enter", protocol.EnterRequest{SessionID: protocol.CTONodeName}), &local); err != nil {
		t.Fatal(err)
	}
	if local.Env["AGENT_NET_CODEX_TOKEN"] == "" || local.Env["DISABLE_AUTOUPDATER"] != "" || !slices.Contains(local.Argv, "--remote-auth-token-env") {
		t.Fatalf("local plan %+v", local)
	}
	handled, remote, err := n.d.ctoEnterQuery(t.Context(), protocol.EnterRequest{SessionID: n.d.ctoSessionID()}, true)
	if !handled || err != nil || len(remote.Argv) != 0 || len(remote.Env) != 0 || !strings.Contains(remote.Note, "only be entered on its own machine") {
		t.Fatalf("remote plan %v %+v %v", handled, remote, err)
	}
}

// Looking at the timeline of a Codex CTO the owner stopped returns the
// conversation as it was at the stop and a line that says the CTO is stopped.
// It starts no app server. A read while the CTO runs is the live thread, as
// before.
func TestStoppedCodexCTOHistoryReadStartsNothing(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	ctoSendID(t, cli, "hello codex")
	eventually(t, "the live timeline shows the turn", func() bool {
		return strings.Contains(string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0})), "hello codex")
	})
	if err := n.d.recordCTOAction("stored action before stop"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.d.stopCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	n.d.cto.mu.Lock()
	running := n.d.codexCTO.runningLocked()
	n.d.cto.mu.Unlock()
	if running {
		t.Fatal("the CTO still runs after the owner stop")
	}
	raw := string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0}))
	n.d.cto.mu.Lock()
	cmd := n.d.codexCTO.cmd
	n.d.cto.mu.Unlock()
	if cmd != nil {
		t.Fatal("reading the timeline started the stopped Codex CTO")
	}
	if !strings.Contains(raw, "hello codex") {
		t.Fatalf("the message from before the stop is missing: %s", raw)
	}
	if !strings.Contains(raw, "stored action before stop") {
		t.Fatalf("the stored action is missing: %s", raw)
	}
	if !strings.Contains(raw, "The CTO is stopped") {
		t.Fatalf("the timeline does not say the CTO is stopped: %s", raw)
	}
}

// Stopping the CTO again while it is down keeps the conversation saved at the
// first stop, because there is no live process to save and nothing replaces it.
func TestStoppedCodexCTOHistoryReadKeepsTheEarlierSave(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	ctoSendID(t, cli, "hello codex")
	eventually(t, "the live timeline shows the turn", func() bool {
		return strings.Contains(string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0})), "hello codex")
	})
	ctx := context.Background()
	if _, err := n.d.stopCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := n.d.stopCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	raw := string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0}))
	if !strings.Contains(raw, "hello codex") {
		t.Fatalf("the second stop lost the saved conversation: %s", raw)
	}
}

// A Codex CTO that never answers the read of its thread cannot hang the owner
// stop: the save gives up, the process is stopped, and the conversation saved
// at the earlier stop is still shown.
func TestCodexCTOStopDoesNotWaitForAHungSave(t *testing.T) {
	hang := filepath.Join(t.TempDir(), "hang")
	t.Setenv(envFakeHangReads, hang)
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	ctoSendID(t, cli, "hello codex")
	eventually(t, "the live timeline shows the turn", func() bool {
		return strings.Contains(string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0})), "hello codex")
	})
	if _, err := n.d.stopCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctoSendID(t, cli, "second codex")
	eventually(t, "the live timeline shows the second turn", func() bool {
		return strings.Contains(string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0})), "second codex")
	})
	n.d.cto.mu.Lock()
	pid := n.d.codexCTO.cmd.Process.Pid
	n.d.cto.mu.Unlock()
	if err := os.WriteFile(hang, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stopCTOWithin(t, n.d, pid)
	n.d.cto.mu.Lock()
	cmd := n.d.codexCTO.cmd
	n.d.cto.mu.Unlock()
	if cmd != nil {
		t.Fatal("the Codex CTO still runs after the owner stop")
	}
	raw := string(cli.mustCall(protocol.OpCTOEvents, map[string]int{"index": 0}))
	if !strings.Contains(raw, "hello codex") || !strings.Contains(raw, "The CTO is stopped") {
		t.Fatalf("the conversation saved at the earlier stop is not shown: %s", raw)
	}
	if strings.Contains(raw, "second codex") {
		t.Fatalf("the unfinished save replaced the earlier one: %s", raw)
	}
}

// stopCTOWithin runs the owner stop and fails when it does not return within
// five seconds, then waits until the process with pid is gone.
func stopCTOWithin(t *testing.T, d *Daemon, pid int) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := d.stopCTOSession(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the owner stop hung on a harness that does not answer")
	}
	eventually(t, "the CTO process is gone", func() bool {
		return syscall.Kill(pid, 0) != nil
	})
}
