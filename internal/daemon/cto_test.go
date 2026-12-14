package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A trust in a start already covers the folder's own .mcp.json servers, so the
// brief no longer sends the CTO to a separate mcp_servers step for one start.
func TestCTOBriefBatchesTrustAndMCPApproval(t *testing.T) {
	for _, want := range []string{"trusts the folder and approves the .mcp.json servers", "do not file a separate mcp_servers change"} {
		if !strings.Contains(ctoBrief, want) {
			t.Errorf("ctoBrief lacks %q", want)
		}
	}
	if strings.Contains(ctoBrief, "When a start fails with mcp_approval_needed") {
		t.Error("ctoBrief still sends the CTO to a separate mcp_servers step for a start")
	}
}

func TestCTOBriefTeachesGraphUse(t *testing.T) {
	for _, want := range []string{"with view guide", "rule auto", "depends", "diff", "undo", "Act at once", "node_remove", "agent_tombstone", "repo_archive", "machine_remove", "machine_rotate", "owner_words", "including questions for the owner", "workers", "settings", "Write charters as short rules", "1200 characters"} {
		if !strings.Contains(ctoBrief, want) {
			t.Errorf("ctoBrief lacks %q", want)
		}
	}
}

func TestCTOModelsAreSavedPerHarnessAndUsedByEachRuntime(t *testing.T) {
	sessions, _ := useFakeClaude(t)
	n, f, _ := startCodexCTONode(t, func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, &fsClaudeAdapter{dir: sessions})
		c.HarnessPaths["claude"] = os.Args[0]
	})
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	setCTOHarness(t, cli, "claude", "sonnet")

	var settings protocol.CTOSettings
	if err := json.Unmarshal(cli.mustCall("cto_settings", nil), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Harness != "claude" || settings.Model != "sonnet" || settings.CodexModel != "gpt-fake" || settings.ClaudeModel != "sonnet" {
		t.Fatalf("settings after changing Claude model: %+v", settings)
	}

	codex, claude := "codex", "claude"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &codex})
	thread := ctoSendID(t, cli, "Codex model")
	if got := sharedThreadParams(f, thread)["model"]; got != "gpt-fake" {
		t.Fatalf("Codex started with model %v", got)
	}

	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &claude})
	cli.mustCall("cto_send", map[string]string{"text": "Claude model"})
	claudeRec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
	if got := argValue(claudeRec.Args, "--model"); got != "sonnet" {
		t.Fatalf("Claude started with model %q", got)
	}
}

func TestCTOLegacyModelMigratesToMatchingHarnessSlot(t *testing.T) {
	for _, tc := range []struct {
		model, harness, wantClaude string
	}{
		// An OpenCode harness and model move to Claude with its own default.
		{model: "opencode-go/deepseek-v4.1-flash", harness: "opencode"},
		{model: "sonnet", harness: "claude", wantClaude: "sonnet"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
			g := startGateway(t, t.TempDir(), "")
			n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour})
			c, ok := n.d.integrationsClient()
			if !ok {
				t.Fatal("integrations client unavailable")
			}
			body, err := json.Marshal(protocol.CTOSettings{Model: tc.model, Harness: tc.harness})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPut, c.URL+"/v1/cto-settings", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+c.Token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := c.HTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode/100 != 2 {
				t.Fatalf("seed legacy setting: %s", resp.Status)
			}

			var settings protocol.CTOSettings
			if err := json.Unmarshal(cliClient(t, n).mustCall("cto_settings", nil), &settings); err != nil {
				t.Fatal(err)
			}
			if settings.Harness != "claude" || settings.ClaudeModel != tc.wantClaude {
				t.Fatalf("migrated settings: %+v", settings)
			}
		})
	}
}

func TestCTOMethodsOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	for _, method := range []string{"cto_send", "cto_new", "cto_settings", "cto_enter"} {
		want := "only available to the owner"
		if _, err := pi.call(method, map[string]any{"text": "x"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", method, err)
		}
	}
}

// Only the process tree of the CTO's Claude job is a CTO peer.
func TestCTOPrivatePeerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour})
	outsider := dialLocal(t, n.sock)
	if _, err := outsider.call("hello", map[string]string{"client": "cto-mcp"}); err == nil {
		t.Fatal("unrelated process accepted as CTO")
	}
	job := startThrowaway(t, false)
	token, ok := procToken(job.pid)
	if !ok {
		t.Fatal("no process token")
	}
	n.d.claudeCTO.root.Store(&claudeRoleRoot{pid: job.pid, token: token})
	defer n.d.claudeCTO.root.Store(nil)
	if !n.d.isCTOPeer(job.pid) {
		t.Fatal("the CTO's job was refused")
	}
	if n.d.isCTOPeer(os.Getpid()) {
		t.Fatal("unrelated process was accepted")
	}
	if _, err := outsider.call("hello", map[string]string{"client": "cto-mcp"}); err == nil {
		t.Fatal("unrelated process accepted after start")
	}
}

// The CTO's tools work end to end over `agent-net cto-mcp --codex`.
func TestCTOToolsThroughCodexMCP(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	f := startFakeShared(t)
	f.autoTurn = true
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, WorkerSettings{}, codexCTOConfig(f))
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.cli.mustCall(protocol.OpWorkerProfileAdd, protocol.WorkerProfileRequest{Harness: "opencode", Model: "fake/m1"})
	score := 51.0
	w.cli.mustCall(protocol.OpScoresSet, protocol.ScoreSetRequest{Model: "fake/m1", Score: &score})
	w.cli.mustCall(protocol.OpWorkerProvidersSet, protocol.WorkerProviders{Providers: []string{"fake"}})
	peer, _ := helloPi(t, w.node, "target", "/w/target", true)
	setCTOHarness(t, w.cli, "codex", "gpt-fake")
	thread := ctoSendID(t, w.cli, "start")
	sh := startShim(t, w.node, ctoShim)
	call := func(name string, args map[string]any) {
		t.Helper()
		if text, isErr := sh.tool(thread, name, args); isErr {
			t.Fatalf("%s: %s", name, text)
		}
	}
	callErr := func(name string, args map[string]any) string {
		t.Helper()
		text, isErr := sh.tool(thread, name, args)
		if !isErr {
			t.Fatalf("%s: want error, got %s", name, text)
		}
		return text
	}
	call("graph_change", map[string]any{"action": "node_add", "name": "architecture"})
	call("graph_change", map[string]any{"action": "node_add", "name": "component"})
	call("graph_change", map[string]any{"action": "charter_set", "node": "architecture", "attr": "purpose", "value": "design"})
	var changes []protocol.CharterChange
	if err := json.Unmarshal(w.cli.mustCall("charter_history", map[string]any{"node": "architecture"}), &changes); err != nil || len(changes) != 1 || changes[0].By != "cto" {
		t.Fatalf("CTO history: %+v %v", changes, err)
	}

	call("graph_change", map[string]any{"action": "edge_set", "from": "architecture", "to": "component", "kind": "depends"})
	call("graph_change", map[string]any{"action": "edge_remove", "from": "architecture", "to": "component", "kind": "depends"})
	call("graph_change", map[string]any{"action": "undo"})
	call("graph_change", map[string]any{"action": "edge_remove", "from": "architecture", "to": "component", "kind": "depends"})
	// node_remove without owner_words is refused; with owner_words it applies.
	words := "please remove component"
	errMsg := callErr("graph_change", map[string]any{"action": "node_remove", "name": "component"})
	if !strings.Contains(errMsg, "needs the owner's approval") || !strings.Contains(errMsg, "call again with owner_words") {
		t.Fatalf("node_remove refusal: got %q", errMsg)
	}
	ctoOwnerSays(t, w.d, words)
	call("graph_change", map[string]any{"action": "node_remove", "name": "component", "owner_words": words})
	call("agent_machines_find", map[string]any{})
	call("agent_projects_find", map[string]any{})
	call("graph_change", map[string]any{"action": "settings_set", "node": "architecture", "setting": "merge_authority", "value": "ask"})
	call("agent_mcp_servers_find", map[string]any{})
	call("agent_sessions_find", map[string]any{})
	var agents protocol.AgentsResult
	json.Unmarshal(w.cli.mustCall("list", nil), &agents)
	target := ""
	for _, a := range agents.Agents {
		if a.Harness == "pi" {
			target = a.SessionID
		}
	}
	if target == "" {
		t.Fatal("peer missing")
	}
	call("agent_message_send", map[string]any{"to": target, "body": "hello"})
	var sent protocol.Message
	select {
	case msg := <-peer.Pushes:
		sent = msg
		if msg.FromCTO || msg.From != w.d.ctoSessionID() {
			t.Fatalf("plain CTO sender: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("message not delivered")
	}
	var incoming protocol.MessageSent
	rawIncoming := peer.mustCall("reply", map[string]any{"message_id": sent.ID, "body": "question"})
	if err := json.Unmarshal(rawIncoming, &incoming); err != nil || incoming.Message == nil {
		t.Fatalf("incoming message: %s %v", rawIncoming, err)
	}
	call("agent_message_reply", map[string]any{"message": incoming.Message.ID, "body": "answer"})
	select {
	case msg := <-peer.Pushes:
		if msg.FromCTO || msg.From != w.d.ctoSessionID() || msg.ParentID != incoming.Message.ID || msg.Body != "answer" {
			t.Fatalf("CTO reply: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CTO reply not delivered")
	}
	call("agent_sessions_find", map[string]any{"session": target})
	call("worker_change", map[string]any{"action": "start", "project": "shop", "task": "test"})
	eventually(t, "approved worker task comes from the owner", func() bool {
		workers := w.workers(t)
		if len(workers) != 1 {
			return false
		}
		for _, m := range w.messagesOf(t, workers[0].SessionID) {
			if m.Type == protocol.TypeRequest && m.From == w.ownerID() && !m.FromCTO {
				return true
			}
		}
		return false
	})
	lines := ctoTimelineActions(t, w.cli)
	joined := strings.Join(lines, "|")
	for _, want := range []string{"read sessions", "charter architecture", "sent to", "worker "} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in actions: %+v", want, lines)
		}
	}
	if _, err := w.d.runCTOTool(context.Background(), "graph_change", json.RawMessage(`{"action":"charter_set","node":"missing","attr":"purpose","value":"x"}`)); err == nil {
		t.Fatal("bad graph write succeeded")
	}
	lines = ctoTimelineActions(t, w.cli)
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "failed charter_set") {
		t.Fatalf("failed action missing: %+v", lines)
	}
	var history []protocol.CTOGraphChange
	if err := json.Unmarshal(w.cli.mustCall("cto_graph_history", nil), &history); err != nil || len(history) == 0 {
		t.Fatalf("history: %+v %v", history, err)
	}
	w.cli.mustCall("graph_undo", protocol.GraphUndoRequest{ID: history[len(history)-1].ID, CTOChat: true})
	lines = ctoTimelineActions(t, w.cli)
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "undid graph change") {
		t.Fatalf("undo action: %+v", lines)
	}
	w.cli.mustCall("cto_new", nil)
	// A new conversation has no lines from the one before.
	if lines = ctoTimelineActions(t, w.cli); len(lines) != 0 {
		t.Fatalf("the old conversation's actions are in the new one: %+v", lines)
	}

}

func TestCTOUndoBeforeFirstMessageIsKept(t *testing.T) {
	n, _, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	// The CTO session is not registered before its first start, so read the
	// timeline the way session_text does behind its name check.
	actions := func() []string {
		t.Helper()
		out, err := n.d.ctoEvents(context.Background(), 0)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, a := range out.Actions {
			lines = append(lines, a.Text)
		}
		return lines
	}
	if _, err := n.d.call(context.Background(), "node.add", map[string]any{"name": "architect", "by": "cto"}); err != nil {
		t.Fatal(err)
	}
	var history []protocol.CTOGraphChange
	if err := json.Unmarshal(cli.mustCall("cto_graph_history", nil), &history); err != nil || len(history) != 1 {
		t.Fatalf("history: %+v %v", history, err)
	}
	cli.mustCall("cto_new", nil)
	cli.mustCall("graph_undo", protocol.GraphUndoRequest{ID: history[0].ID, CTOChat: true})
	if lines := actions(); len(lines) != 1 || !strings.Contains(lines[0], "undid graph change") {
		t.Fatalf("undo: %+v", lines)
	}
	if thread, err := n.d.ctoConversation("codex"); err != nil || thread != "" {
		t.Fatalf("undo started a thread: %q %v", thread, err)
	}
	cli.mustCall("cto_send", map[string]string{"text": "hello"})
	if lines := actions(); len(lines) != 1 {
		t.Fatalf("undo lost after send: %+v", lines)
	}
	// The undo belongs to the conversation that ends and does not move to the
	// new one.
	cli.mustCall("cto_new", nil)
	if lines := actions(); len(lines) != 0 {
		t.Fatalf("the old conversation's undo after cto_new: %+v", lines)
	}
}

// ctoCharterHead starts the charter block of a CTO's first message.
const ctoCharterHead = "[agent-net] Your agent charter:"

func TestCTOBriefProjectResearchAndCharters(t *testing.T) {
	for _, want := range []string{
		"To learn about a project, find it with the `agent_projects_find` and `agent_sessions_find` tools (machine, folder, live sessions).",
		"You have your harness's built-in tools, as a coding session has. For work inside a project, send its live session a request and use its answer.",
		"For a charter, ask the project's lead for the text in a message, following the charter guide; apply it with `graph_change` charter_set and show the owner the diff.",
	} {
		if !strings.Contains(ctoBrief, want) {
			t.Errorf("CTO brief missing %q", want)
		}
	}
}

func TestCTOBriefRareOpsWorkflow(t *testing.T) {
	for _, want := range []string{"rare ops", "cto_ops_list lists them and cto_op runs one"} {
		if !strings.Contains(ctoBrief, want) {
			t.Errorf("CTO brief lacks %q", want)
		}
	}
}

func TestCTOBriefDirectsGraphLocationLookup(t *testing.T) {
	want := "`agent_projects_find` and `agent_sessions_find` list where a project lives and its live sessions."
	if !strings.Contains(ctoBrief, want) {
		t.Fatalf("CTO brief missing %q", want)
	}
}

func TestCTONewProjectRecipe(t *testing.T) {
	for _, want := range []string{"projects_layout", "your own ordered CTO list", "one short question", "project_change", "Report the result and session location"} {
		if !strings.Contains(ctoBrief, want) {
			t.Errorf("CTO brief lacks %q", want)
		}
	}
}

func TestCTOLearnedProjectPlacement(t *testing.T) {
	s, err := openState(seededStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	d := &Daemon{st: s}
	ctx := context.Background()
	if _, err := d.runCTOToolRaw(ctx, "cto_placement_memory", json.RawMessage(`{"action":"save","purpose":"company knowledge tools","placement":"lab:~/code/work"}`)); err != nil {
		t.Fatal(err)
	}
	result, err := d.runCTOToolRaw(ctx, "cto_placement_memory", json.RawMessage(`{"action":"read"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	if !strings.Contains(string(raw), "company knowledge tools") || !strings.Contains(string(raw), "lab:~/code/work") {
		t.Fatalf("memory: %s", raw)
	}
	if !strings.Contains(ctoBrief, "cto_placement_memory") {
		t.Fatal("brief does not read placement memory")
	}
}
