package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestCTOAtOnceRouting(t *testing.T) {
	cases := []struct {
		name, args string
		needWords  bool
	}{
		{"graph_change", `{"action":"team_create"}`, false},
		{"graph_change", `{"action":"edge_set","mode":"auto"}`, false},
		{"graph_change", `{"action":"settings_set","setting":"deploy_rule"}`, false},
		{"settings_change", `{"area":"protected_providers"}`, true},
		{"mcp_change", `{"action":"add"}`, false},
		{"session_change", `{"action":"rename"}`, false},
		{"sessions_archive", `{}`, false},
		{"graph_change", `{"action":"node_remove"}`, true},
		{"graph_change", `{"action":"agent_tombstone"}`, true},
		{"graph_change", `{"action":"repo_archive"}`, true},
		{"settings_change", `{"area":"machine_remove"}`, true},
		{"settings_change", `{"area":"machine_rotate"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name+tc.args, func(t *testing.T) {
			ran := false
			_, err := routeCTOTool(context.Background(), tc.name, json.RawMessage(tc.args), func(context.Context, string, json.RawMessage) (any, error) { ran = true; return nil, nil })
			refused := err != nil && strings.Contains(err.Error(), "needs the owner's approval")
			if refused != tc.needWords || ran == tc.needWords {
				t.Fatalf("refused=%v ran=%v err=%v", refused, ran, err)
			}
		})
	}
}

func TestCTOAtOnceGraphInbox(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	if _, err := w.d.call(context.Background(), "hello", map[string]any{"hostname": "fixture", "version": "v0.4.145", "graph_refs": true}); err != nil {
		t.Fatal(err)
	}
	waitGraphCutover(t, g)
	if err := w.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := w.d.runCTOToolRaw(context.Background(), "graph_change", json.RawMessage(`{"action":"team_create","name":"alpha","purpose":"Shared work"}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCTOImmediate(t, res)
	teams, err := g.gw.Store().Teams()
	if err != nil || len(teams) != 1 || !teams[0].Active || teams[0].Name != "alpha" {
		t.Fatalf("team create: %+v %v", teams, err)
	}
}

func TestCTOTeamPurposeInboxUndo(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	if _, err := w.d.call(context.Background(), "hello", map[string]any{"hostname": "fixture", "version": "v0.4.145", "graph_refs": true}); err != nil {
		t.Fatal(err)
	}
	waitGraphCutover(t, g)
	w.cli.mustCall("team_write", map[string]any{"action": "create", "team_id": "forge", "name": "forge", "purpose": "Old purpose"})
	if err := w.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := w.d.runCTOToolRaw(context.Background(), "graph_change", json.RawMessage(`{"action":"team_purpose","team":"forge","purpose":"New purpose","reason":"finget and tenebrae joined"}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCTOImmediate(t, res)
	teams, err := g.gw.Store().Teams()
	if err != nil || len(teams) != 1 || teams[0].Purpose != "New purpose" {
		t.Fatalf("purpose: %+v %v", teams, err)
	}
}

func TestCTOAsOwnerSendsAtOnce(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	_, id := helloPi(t, w.node, "receiver", "/fixture", true)
	if err := w.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"to": id, "body": "owner instruction", "as_owner": true})
	result, err := w.d.runCTOToolRaw(context.Background(), "agent_message_send", args)
	if err != nil {
		t.Fatal(err)
	}
	receipts, ok := result.(messageReceipts)
	if !ok || len(receipts.Sent) != 1 {
		t.Fatalf("receipt: %#v", result)
	}
	m, ok, err := g.gw.Store().Message(receipts.Sent[0].MessageID)
	if err != nil || !ok || !m.FromCTO || !m.OwnerApproved {
		t.Fatalf("message: %+v %v", m, err)
	}
	if got := codexFrame(m); !strings.Contains(got, protocol.CTONote) {
		t.Fatalf("missing owner note: %q", got)
	}
}

func TestCTOSettingsAtOnceInboxUndo(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := n.d.runCTOToolRaw(ctx, "settings_change", json.RawMessage(`{"area":"values_write","changes":[{"key":"workers.auto_continue","level":"network","scope":"network","value":false}],"reason":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCTOImmediate(t, result)
}

func TestCTOAtOnceActionsLeaveInbox(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	useHelper(t)
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	cli := cliClient(t, n)
	ctx := context.Background()
	_, sid := helloPi(t, n, "rename-test", "/work/test", true)
	cli.mustCall("node_add", map[string]string{"name": "first"})
	cli.mustCall("node_add", map[string]string{"name": "second"})
	if _, err := g.gw.Store().AddProjects(n.cfg.NodeID, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: "display-project", Path: "/work/display-project"}}}); err != nil {
		t.Fatal(err)
	}
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	words := "set the protected providers"
	ctoOwnerSays(t, n.d, "please "+words)
	offline, err := g.gw.Store().UpsertSession(n.cfg.NodeID, protocol.SessionInfo{Harness: "pi", NativeID: "offline", Cwd: "/tmp/offline"})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.gw.Store().SetSessionOffline(n.cfg.NodeID, offline); err != nil {
		t.Fatal(err)
	}
	cli.mustCall(protocol.OpProtectedProvidersSet, protocol.ProtectedProviders{Providers: []string{"old"}, Reason: "before"})
	server := map[string]any{"name": "cto-test", "transport": "stdio", "command": os.Args[0], "args": []string{"-test.run=XXX"}, "env": []string{helperEnv, "GORACE"}}
	cases := []struct {
		name string
		args any
		undo string
	}{
		{"graph_change", map[string]any{"action": "edge_set", "from": "first", "to": "second", "kind": "depends", "rule": "auto"}, "graph_undo"},
		{"graph_change", map[string]any{"action": "settings_set", "node": "first", "setting": "deploy_rule", "value": "owner"}, "graph_undo"},
		{"settings_change", map[string]any{"area": "protected_providers", "protected_providers": []string{"fixture"}, "reason": "test", "owner_words": words}, "protected_providers_set"},
		{"mcp_change", map[string]any{"action": "add", "server": server}, "mcp_remove"},
		{"mcp_change", map[string]any{"action": "enable", "name": "cto-test", "enabled": false}, "mcp_enable"},
		{"session_change", map[string]any{"action": "rename", "session_id": sid, "name": "renamed"}, "session_rename"},
		{"session_change", map[string]any{"action": "trust", "session_id": sid, "on": true}, "session_trust"},
		{"project_change", map[string]any{"action": "display", "project": "display-project", "name": "First"}, "project_display_set"},
		{"settings_change", map[string]any{"area": "notifications", "disabled": true}, ""},
		{"sessions_archive", map[string]any{"ids": []string{offline}}, "sessions_archive"},
	}
	for _, tc := range cases {
		t.Run(tc.name+tc.undo, func(t *testing.T) {
			args, _ := json.Marshal(tc.args)
			result, err := n.d.runCTOToolRaw(ctx, tc.name, args)
			if err != nil {
				t.Fatal(err)
			}
			assertCTOImmediate(t, result)
		})
	}
	if _, ok, err := g.gw.Store().Agent(offline); err != nil || ok {
		t.Fatalf("session not archived: %v %v", ok, err)
	}
	var info protocol.ProtectedProviders
	if err := json.Unmarshal(cli.mustCall(protocol.OpProtectedProvidersGet, nil), &info); err != nil || len(info.Providers) != 1 || info.Providers[0] != "fixture" {
		t.Fatalf("providers %+v %v", info, err)
	}
}

// Without the owner's words the five owner-only actions are refused with one
// line that tells the CTO to ask him. Nothing runs and nothing is stored.
func TestCTOOwnerOnlyActionsRefuseWithoutOwnerWords(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	owner := startNode(t, g, nodeOpts{cfg: func(c *Config) { c.Version = "v0.4.145" }})
	target := startNode(t, g, nodeOpts{cfg: func(c *Config) { c.Version = "v0.4.145" }})
	cli := cliClient(t, owner)
	ctx := context.Background()
	waitGraphCutover(t, g)
	cli.mustCall("node_add", map[string]string{"name": "keep-node"})
	cli.mustCall("repo_create", map[string]string{"name": "keep-repo"})
	cli.mustCall("agent_create", map[string]string{"name": "keep-agent"})
	for _, tc := range []struct{ tool, args string }{
		{"graph_change", `{"action":"node_remove","name":"keep-node"}`},
		{"graph_change", `{"action":"repo_archive","ref":{"kind":"repo","id":"keep-repo"}}`},
		{"graph_change", `{"action":"agent_tombstone","ref":{"kind":"agent","id":"keep-agent"}}`},
		{"settings_change", `{"area":"machine_remove","node_id":"` + target.cfg.NodeID + `"}`},
		{"settings_change", `{"area":"machine_rotate","node_id":"` + target.cfg.NodeID + `"}`},
	} {
		_, err := owner.d.runCTOToolRaw(ctx, tc.tool, json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), "needs the owner's approval") || !strings.Contains(err.Error(), "owner_words") || strings.Contains(err.Error(), "\n") {
			t.Fatalf("%s: want a one-line refusal, got %v", tc.args, err)
		}
	}
	for _, ref := range []protocol.GraphRef{{Kind: "agent", ID: "keep-node"}, {Kind: "repo", ID: "keep-repo"}, {Kind: "agent", ID: "keep-agent"}} {
		if graph, err := g.gw.Store().GraphForRef(&ref); err != nil || len(graph.Nodes) != 1 {
			t.Fatalf("%s left the graph without the owner's words: %+v %v", ref.ID, graph, err)
		}
	}
	if !target.d.Connected() {
		t.Fatal("the target machine was removed or rotated without the owner's words")
	}
}
func TestCTOProfileChangeUndoPreservesExisting(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := w.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().AddWorkerProfile(protocol.WorkerProfile{Name: "review", Harness: "opencode", Model: "fake/m1", Effort: "low", AddedBy: w.ownerID()}, "owner"); err != nil {
		t.Fatal(err)
	}
	words := "switch review to high effort"
	ctoOwnerSays(t, w.d, "please "+words)
	args := json.RawMessage(`{"area":"worker_profile_add","name":"review","harness":"opencode","model":"fake/m1","effort":"high","owner_words":"` + words + `"}`)
	if _, err := w.d.runCTOToolRaw(ctx, "settings_change", args); err != nil {
		t.Fatal(err)
	}
	profiles, err := g.gw.Store().WorkerProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Effort != "high" {
		t.Fatalf("profile not updated: %+v %v", profiles, err)
	}
}

// The CTO's direct agent tools cannot carry the owner's words, so a CTO call
// is refused. The merged settings_change path is the CTO's way to change these
// owner values, and it records one action line.
func TestCTODirectSettingsToolsNeedOwnerWords(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := w.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	words := "change the worker settings"
	ctoOwnerSays(t, w.d, "please "+words)
	if err := g.gw.Store().AddWorkerProfile(protocol.WorkerProfile{Name: "review", Harness: "opencode", Model: "fake/m1", Effort: "low", AddedBy: w.ownerID()}, "owner"); err != nil {
		t.Fatal(err)
	}
	w.cli.mustCall(protocol.OpProtectedProvidersSet, protocol.ProtectedProviders{Providers: []string{"old"}, Reason: "before"})
	actions := func() int {
		var n int
		if err := w.d.st.db.QueryRow(`SELECT COUNT(*) FROM cto_actions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	profile := func() protocol.WorkerProfile {
		profiles, err := g.gw.Store().WorkerProfiles()
		if err != nil || len(profiles) != 1 {
			t.Fatalf("profiles %+v %v", profiles, err)
		}
		return profiles[0]
	}
	protected := func() bool {
		var info protocol.ProtectedProviders
		_ = json.Unmarshal(w.cli.mustCall(protocol.OpProtectedProvidersGet, nil), &info)
		return len(info.Providers) == 1 && info.Providers[0] == "fixture"
	}
	for _, tc := range []struct {
		tool, direct, change string
		applied              func() bool
	}{
		{"agent_protected_providers_set", `{"protected_providers":["fixture"],"reason":"test"}`,
			`{"area":"protected_providers","protected_providers":["fixture"],"reason":"test"}`, protected},
		{"agent_worker_profile_add", `{"name":"review","harness":"opencode","model":"fake/m1","effort":"high"}`,
			`{"area":"worker_profile_add","name":"review","harness":"opencode","model":"fake/m1","effort":"high"}`, func() bool { return profile().Effort == "high" }},
		{"agent_worker_profile_remove", `{"name":"review"}`,
			`{"area":"worker_profile_remove","name":"review"}`, func() bool { profiles, err := g.gw.Store().WorkerProfiles(); return err == nil && len(profiles) == 0 }},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			if _, err := w.d.runCTOTool(ctx, tc.tool, json.RawMessage(tc.direct)); err == nil || !strings.Contains(err.Error(), "owner") {
				t.Fatalf("direct tool without the owner's words: err=%v, want a refusal naming the owner", err)
			}
			if tc.applied() {
				t.Fatal("the refused direct tool changed the value")
			}
			beforeActions := actions()
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.change), &args); err != nil {
				t.Fatal(err)
			}
			args["owner_words"] = words
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.d.runCTOTool(ctx, "settings_change", raw); err != nil {
				t.Fatal(err)
			}
			if !tc.applied() {
				t.Fatal("the merged change with the owner's words was not applied")
			}
			if n := actions() - beforeActions; n != 1 {
				t.Fatalf("%d action lines, want 1", n)
			}
		})
	}
}

func TestCTOMachineRenameInboxUndo(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	cli := cliClient(t, n)
	cli.mustCall(protocol.OpNodeRename, protocol.NodeRenameRequest{NodeID: n.cfg.NodeID, Name: "old-name"})
	args, _ := json.Marshal(map[string]any{"area": "machine_name", "node_id": n.cfg.NodeID, "name": "new-name"})
	if _, err := n.d.runCTOToolRaw(ctx, "settings_change", args); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodeList(t, cli) {
		if node.NodeID == n.cfg.NodeID && node.DisplayName != "new-name" {
			t.Fatalf("name was not updated: %+v", node)
		}
	}
}

func TestCTOScoreAndIntegrationsInboxUndo(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	oldIntegrations := protocol.Integrations{PolicyHook: true}
	if err := g.gw.Store().SetIntegrations(oldIntegrations, "owner"); err != nil {
		t.Fatal(err)
	}
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.ApplyIntegrations = func(protocol.Integrations, func(string, ...any)) error { return nil }
	}})
	cli := cliClient(t, n)
	oldScore := 40.0
	cli.mustCall(protocol.OpScoresSet, protocol.ScoreSetRequest{Model: "fixture", Score: &oldScore})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	words := "raise the score and turn on peer messages"
	ctoOwnerSays(t, n.d, "please "+words)
	for _, tc := range []struct {
		area, args string
	}{
		{"score", `{"area":"score","model":"fixture","score":80,"owner_words":"` + words + `"}`},
		{"integrations", `{"area":"integrations","peer_messages":true,"owner_words":"` + words + `"}`},
	} {
		t.Run(tc.area, func(t *testing.T) {
			if _, err := n.d.runCTOToolRaw(ctx, "settings_change", json.RawMessage(tc.args)); err != nil {
				t.Fatal(err)
			}
		})
	}
	var scores []protocol.ModelScore
	if err := json.Unmarshal(cli.mustCall(protocol.OpScoresGet, nil), &scores); err != nil || len(scores) != 1 || scores[0].Score != 80 {
		t.Fatalf("score not updated: %+v %v", scores, err)
	}
	var integrations protocol.IntegrationsResult
	if err := json.Unmarshal(cli.mustCall(protocol.OpIntegrationsGet, nil), &integrations); err != nil || !integrations.Integrations.PeerMessages {
		t.Fatalf("integrations not updated: %+v %v", integrations, err)
	}
}

// The CTO's dedicated settings actions store owner values, so each takes the
// owner or the owner's verified words, like the settings path does. Without
// them nothing changes; with a verified quote it applies.
func TestCTOOwnerValueActionsNeedOwnerWords(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.ApplyIntegrations = func(protocol.Integrations, func(string, ...any)) error { return nil }
	}})
	cli := cliClient(t, n)
	ctx := context.Background()
	words := "change my worker settings"
	ctoOwnerSays(t, n.d, "please "+words)

	type action struct {
		name  string
		area  string
		args  map[string]any
		read  func() string
		after string
	}
	score := func() string {
		var scores []protocol.ModelScore
		if err := json.Unmarshal(cli.mustCall(protocol.OpScoresGet, nil), &scores); err != nil {
			t.Fatal(err)
		}
		for _, s := range scores {
			if s.Match == "fixture" {
				return fmt.Sprint(s.Score)
			}
		}
		return "default"
	}
	actions := []action{
		{"protected providers", "protected_providers", map[string]any{"protected_providers": []string{"fixture"}},
			func() string {
				var got protocol.ProtectedProviders
				if err := json.Unmarshal(cli.mustCall(protocol.OpProtectedProvidersGet, nil), &got); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprint(got.Providers)
			}, "[fixture]"},
		{"worker providers", "worker_providers", map[string]any{"providers": []string{"fixture"}},
			func() string {
				var got protocol.WorkerProviders
				if err := json.Unmarshal(cli.mustCall(protocol.OpWorkerProvidersGet, nil), &got); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprint(got.Providers)
			}, "[fixture]"},
		{"model scores", "score", map[string]any{"model": "fixture", "score": 80},
			score, "80"},
		{"integrations", "integrations", map[string]any{"peer_messages": true},
			func() string {
				var got protocol.IntegrationsResult
				if err := json.Unmarshal(cli.mustCall(protocol.OpIntegrationsGet, nil), &got); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprint(got.Integrations.PeerMessages)
			}, "true"},
		{"cto title", "cto", map[string]any{"title": "Atlas"},
			func() string {
				var got protocol.CTOSettings
				if err := json.Unmarshal(cli.mustCall(protocol.OpCTOSettings, nil), &got); err != nil {
					t.Fatal(err)
				}
				return got.Title
			}, "Atlas"},
		{"worker floors", "operator", map[string]any{"method": "worker_floors_set", "arguments": map[string]any{"floors": map[string]int{"fixture": 30}}},
			func() string {
				var got protocol.WorkerFloors
				if err := json.Unmarshal(cli.mustCall(protocol.OpWorkerFloorsGet, nil), &got); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprint(got.Floors)
			}, "map[fixture:30]"},
		{"time zone", "operator", map[string]any{"method": "timezone_set", "arguments": map[string]any{"name": "Europe/Paris"}},
			func() string {
				var got protocol.TimeZoneSettings
				if err := json.Unmarshal(cli.mustCall(protocol.OpTimeZoneGet, nil), &got); err != nil {
					t.Fatal(err)
				}
				return got.Name
			}, "Europe/Paris"},
	}
	for _, a := range actions {
		t.Run(a.name, func(t *testing.T) {
			before := a.read()
			args := map[string]any{"area": a.area}
			for k, v := range a.args {
				args[k] = v
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := n.d.runCTOToolRaw(ctx, "settings_change", raw); err == nil || !strings.Contains(err.Error(), "owner") {
				t.Fatalf("without the owner's words: err=%v, want a refusal naming the owner", err)
			}
			if got := a.read(); got != before {
				t.Fatalf("refused write changed the value: %s -> %s", before, got)
			}
			args["owner_words"] = words
			raw, err = json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := n.d.runCTOToolRaw(ctx, "settings_change", raw); err != nil {
				t.Fatalf("with the owner's words: %v", err)
			}
			if got := a.read(); got != a.after {
				t.Fatalf("with the owner's words: got %s, want %s", got, a.after)
			}
		})
	}
}

// A rare owner-value operation through cto_op takes the owner's words at the
// top level. Without them it is refused before the operation runs.
func TestCTOOpOwnerValueTakesOwnerWords(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	ctx := context.Background()
	words := "give workers 30 percent of the quota"
	ctoOwnerSays(t, n.d, "please "+words)
	floors := func() string {
		var got protocol.WorkerFloors
		if err := json.Unmarshal(cli.mustCall(protocol.OpWorkerFloorsGet, nil), &got); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(got.Floors)
	}
	call := func(withWords bool) error {
		args := map[string]any{"method": "worker_floors_set", "args": map[string]any{"floors": map[string]int{"fixture": 30}}}
		if withWords {
			args["owner_words"] = words
		}
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		_, err = n.d.runCTOToolRaw(ctx, "cto_op", raw)
		return err
	}
	before := floors()
	if err := call(false); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("without the owner's words: err=%v, want a refusal naming the owner", err)
	}
	if got := floors(); got != before {
		t.Fatalf("refused op changed the floors: %s -> %s", before, got)
	}
	if err := call(true); err != nil {
		t.Fatalf("with the owner's words: %v", err)
	}
	if got := floors(); got != "map[fixture:30]" {
		t.Fatalf("with the owner's words: got %s", got)
	}
}

func TestCTOPlaybookInboxUndo(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	cli := cliClient(t, n)
	pinned := true
	cli.mustCall(protocol.OpPlaybookSet, protocol.PlaybookSetRequest{Model: "fixture", Note: "previous note", Pin: &pinned})
	if _, err := n.d.runCTOToolRaw(ctx, "settings_change", json.RawMessage(`{"area":"playbook","model":"fixture","note":"new note"}`)); err != nil {
		t.Fatal(err)
	}
	note, ok, err := g.gw.Store().PlaybookFor("fixture", "")
	if err != nil || !ok || note.Note != "new note" {
		t.Fatalf("playbook not updated: %+v %v", note, err)
	}
}

// ctoActionCoverage lists what the class table and the routes disagree on: a
// routed action with no class, a class with no route, and a class that is not
// read, minor or proposal. Both tables are the source, so a new action needs no
// test edit.
func ctoActionCoverage(routes map[string]map[string]string, classes map[string]map[string]ctoToolClass) []string {
	tools := map[string]bool{}
	for tool := range routes {
		tools[tool] = true
	}
	for tool := range classes {
		tools[tool] = true
	}
	var names []string
	for tool := range tools {
		names = append(names, tool)
	}
	sort.Strings(names)

	var problems []string
	for _, tool := range names {
		for _, action := range sortedKeys(routes[tool]) {
			class, ok := classes[tool][action]
			if !ok {
				problems = append(problems, fmt.Sprintf("unclassified %s %s", tool, action))
				continue
			}
			switch class {
			case ctoRead, ctoMinor, ctoOwnerOnly:
			default:
				problems = append(problems, fmt.Sprintf("unknown class %q for %s %s", class, tool, action))
			}
		}
		for _, action := range sortedKeys(classes[tool]) {
			if _, ok := routes[tool][action]; !ok {
				problems = append(problems, fmt.Sprintf("class without route %s %s", tool, action))
			}
		}
	}
	return problems
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestCTOActionClassCoverage(t *testing.T) {
	for _, problem := range ctoActionCoverage(ctoChangeActions, ctoActionClasses) {
		t.Error(problem)
	}
}

// TestCTOActionCoverageSeesNewActions proves the check reads both tables: an
// action in one table alone is reported, and the same action in both passes.
func TestCTOActionCoverageSeesNewActions(t *testing.T) {
	route := map[string]map[string]string{"mcp_change": {"fixture_action": "fixture.call"}}
	class := map[string]map[string]ctoToolClass{"mcp_change": {"fixture_action": ctoMinor}}
	for _, tc := range []struct {
		name    string
		routes  map[string]map[string]string
		classes map[string]map[string]ctoToolClass
		want    string
	}{
		{"route without class", route, map[string]map[string]ctoToolClass{}, "unclassified mcp_change fixture_action"},
		{"class without route", map[string]map[string]string{}, class, "class without route mcp_change fixture_action"},
		{"unknown class", route, map[string]map[string]ctoToolClass{"mcp_change": {"fixture_action": "talk"}}, "unknown class"},
		{"classed and routed", route, class, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems := ctoActionCoverage(tc.routes, tc.classes)
			if tc.want == "" {
				if len(problems) != 0 {
					t.Fatalf("want no problem, got %v", problems)
				}
				return
			}
			if len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
				t.Fatalf("want %q, got %v", tc.want, problems)
			}
		})
	}
}
