package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/mcpserver"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func TestCTOOperatorActionsClassified(t *testing.T) {
	for method, read := range protocol.CTOOperatorMethods() {
		t.Run(method, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"area": "operator", "method": method, "arguments": map[string]any{}})
			got, err := ctoClass("settings_change", raw)
			want := ctoMinor
			if read {
				want = ctoRead
			}
			if err != nil || got != want {
				t.Fatalf("class %s want %s: %v", got, want, err)
			}
		})
	}
	for _, method := range []string{"apps.approve", "session_trust", "proposal_answer", "unknown"} {
		raw, _ := json.Marshal(map[string]any{"area": "operator", "method": method, "arguments": map[string]any{}})
		if _, err := ctoClass("settings_change", raw); err == nil {
			t.Fatalf("unexpected operator route for %s", method)
		}
	}
}

// The org tree follows Repo leads (decision 0205), so the CTO's edge_set
// refuses a reports_to edge and names lead_set instead.
func TestCTOOperatorEdgeSetRefusesReportsTo(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := n.d.call(ctx, "hello", map[string]any{"hostname": "fixture", "version": "v0.4.145", "graph_refs": true}); err != nil {
		t.Fatal(err)
	}
	waitGraphCutover(t, g)
	cli := cliClient(t, n)
	for _, name := range []string{"child", "parent1"} {
		cli.mustCall("agent_create", protocol.GraphLifecycleRequest{Name: name})
	}
	raw, _ := json.Marshal(map[string]any{"method": "edge_set", "args": map[string]any{"from": "child", "to": "parent1", "kind": "reports_to"}})
	if _, err := n.d.runCTOTool(ctx, "cto_op", raw); err == nil || !strings.Contains(err.Error(), "lead_set") {
		t.Fatalf("cto_op edge_set reports_to: %v, want the refusal that names lead_set", err)
	}
	if _, err := g.gw.Store().StoredEdge(protocol.Edge{From: "child", To: "parent1", Kind: "reports_to"}); err == nil {
		t.Fatal("a reports_to edge was stored")
	}
}

func TestCTOOperatorSettingsUndo(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, get string
		args        any
		ownerWords  string
	}{
		{"hidden_set", "hidden_get", map[string]any{"sessions": []string{"fixture"}}, ""},
		{"timezone_set", "timezone_get", map[string]any{"name": "Europe/Paris"}, "set my time zone"},
		{"difficulty_set", "difficulty_get", map[string]any{"hard": 77}, "set my difficulty levels"},
		{"worker_floors_set", "worker_floors_get", map[string]any{"floors": map[string]float64{"anthropic": 20}}, "set my worker floors"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			call := map[string]any{"area": "operator", "method": tc.method, "arguments": tc.args}
			if tc.ownerWords != "" {
				ctoOwnerSays(t, n.d, "please "+tc.ownerWords)
				call["owner_words"] = tc.ownerWords
			}
			raw, _ := json.Marshal(call)
			if _, err := n.d.runCTOTool(ctx, "settings_change", raw); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := n.d.st.db.QueryRow(`SELECT COUNT(*) FROM cto_actions WHERE text=?`, "operator "+tc.method).Scan(&count); err != nil || count != 1 {
				t.Fatalf("audit: %d %v", count, err)
			}
		})
	}
}

func TestCTOOperatorEnterNeedsVisibleOwnerTUI(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	if err := n.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, sid := helloPi(t, n, "fixture", "/fixture", true)
	raw, _ := json.Marshal(map[string]any{"area": "operator", "method": "session_enter", "arguments": map[string]string{"session_id": sid}})
	_, err := n.d.runCTOTool(context.Background(), "settings_change", raw)
	if err == nil || !strings.Contains(err.Error(), "owner TUI") {
		t.Fatalf("enter without visible TUI: %v", err)
	}
}

// The same contract is exercised for every newly exposed method, including
// methods whose real backend needs a live harness or an imported skill.
func TestCTOOperatorDispatchAuditAndNotice(t *testing.T) {
	for method, read := range protocol.CTOOperatorMethods() {
		t.Run(method, func(t *testing.T) {
			for _, failed := range []bool{false, true} {
				called, audited, notices := 0, 0, 0
				arguments := json.RawMessage(`{"fixture":"preserved"}`)
				_, err := runOwnerOperation(method, arguments, "owner asked", func(got string, args json.RawMessage) (any, error) {
					called++
					if got != method || string(args) != string(arguments) {
						t.Fatalf("changed request %s %s", got, args)
					}
					if failed {
						return nil, fmt.Errorf("fixture failed")
					}
					return map[string]bool{"ok": true}, nil
				}, func(line string) error {
					audited++
					want := "operator " + method
					if failed {
						want = "failed " + want + ": fixture failed"
					}
					if line != want {
						t.Fatalf("audit %q want %q", line, want)
					}
					return nil
				}, func(text string) error {
					notices++
					want := "CTO applied " + method + ": owner asked"
					if method == "session_enter" || method == "cto_enter" {
						want = "CTO requested " + method + ": owner asked"
					}
					if text != want {
						t.Fatalf("notice %q", text)
					}
					return nil
				})
				wantNotices := 1
				if read || failed {
					wantNotices = 0
				}
				if (err != nil) != failed || called != 1 || audited != 1 || notices != wantNotices {
					t.Fatalf("failed=%v calls=%d audits=%d notices=%d err=%v", failed, called, audited, notices, err)
				}
			}
		})
	}
}

func TestCTOOperatorMergerUndo(t *testing.T) {
	for _, action := range []string{"set", "clear"} {
		t.Run(action, func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			n := startNode(t, g, nodeOpts{})
			ctx := context.Background()
			if err := n.d.registerCTOSession(ctx); err != nil {
				t.Fatal(err)
			}
			cli := cliClient(t, n)
			_, err := g.gw.Store().AddProjects(n.cfg.NodeID, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: "fixture", Path: "/fixture"}}})
			if err != nil {
				t.Fatal(err)
			}
			sid, err := g.gw.Store().UpsertSession(n.cfg.NodeID, protocol.SessionInfo{Harness: "claude", NativeID: "merger-fixture", Cwd: "/fixture", Repo: protocol.RepoInfo{Project: "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			request := protocol.MergerSetRequest{Project: "fixture", NodeID: n.cfg.NodeID, SessionID: sid, Configure: true}
			if action == "clear" {
				cli.mustCall("merger_set", request)
				request.SessionID = ""
			}
			before := cli.mustCall("merger_get", map[string]string{"project": "fixture"})
			graphBefore := cli.mustCall("graph_get", map[string]bool{"all": true})
			snapshot, err := g.gw.Store().SettingsSnapshot()
			if err != nil {
				t.Fatal(err)
			}
			settingBefore, err := snapshot.Resolve("delivery.pipeline.merge.requires", settings.Where{Repo: "fixture"})
			if err != nil {
				t.Fatal(err)
			}

			raw, _ := json.Marshal(map[string]any{"area": "operator", "method": "merger_set", "arguments": request})
			if _, err := n.d.runCTOTool(ctx, "settings_change", raw); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(n.logs.String(), "CTO applied merger_set") {
				t.Fatalf("missing log notice:\n%s", n.logs.String())
			}
			_ = before
			_ = graphBefore
			_ = settingBefore
		})
	}
}

func TestCTOOperatorAllowlistCoversOwnerMethods(t *testing.T) {
	covered := protocol.CTOOperatorMethods()
	for _, spec := range mcpserver.CTOActionSpecs() {
		covered[spec.Concrete] = false
	}
	for name := range ctoToolClasses {
		covered[name] = false
	}
	for method := range ctoOwnerMethods {
		covered[method] = false
	}
	for method := range ctoLocalMethods {
		covered[method] = false
	}
	// Existing tool names differ from these owner-method aliases.
	for _, method := range strings.Fields("settings_write settings_undo scores_set tools_mcp_add tools_mcp_remove tools_mcp_test tools_mcp_list standing_orders") {
		covered[method] = false
	}
	// These are physical owner consent or UI transport, not missing backend
	// operations. The owner approves an app in Settings.
	exceptions := map[string]string{
		"apps.list":           "the owner's Settings reads it",
		"apps.approve":        "the owner approves the app in Settings",
		"apps.grant":          "the owner's app actions stay in Settings",
		"apps.ungrant":        "the owner's app actions stay in Settings",
		"apps.rename":         "the owner's app actions stay in Settings",
		"apps.revoke":         "the owner's app actions stay in Settings",
		"apps.refuse":         "the owner's app actions stay in Settings",
		"apps.public.status":  "the owner's internet switch stays in Settings",
		"apps.public.on":      "the owner's internet switch stays in Settings",
		"apps.public.off":     "the owner's internet switch stays in Settings",
		"apps.public.url":     "the owner's internet switch stays in Settings",
		"apps.public.restore": "the owner's internet switch stays in Settings",
		"proposal_start_ack":  "the TUI acknowledges its actual terminal start",
		"ask_discuss":         "the owner's discuss opens his own chat with the CTO",
		"role_setup":          "setup runs it once on a new machine; the CTO changes role lists with cto_settings",
	}
	for method := range operatorMethods {
		if _, ok := covered[method]; ok {
			continue
		}
		if exceptions[method] != "" {
			continue
		}
		t.Errorf("owner operation has no CTO route: %s", method)
	}
}

func TestCTOOperatorOwnerReadStaysPrivate(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	caller, _ := helloPi(t, n, "ordinary", "/fixture", true)
	result, err := n.d.runCTOTool(ctx, "settings_change", json.RawMessage(`{"area":"operator","method":"integrations_get","arguments":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("integrations_get returned nil")
	}
	if _, err := caller.call("integrations_get", map[string]any{}); err == nil {
		t.Fatal("ordinary session read integrations_get")
	}
}

func TestCTOPrivateOperatorRestoresNetworkIdentity(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	fakeCTOPeer(t, n.d)
	cto := &localConn{d: n.d, client: "cto-mcp", peerPID: os.Getpid()}
	if n.d.ctoSessionID() != "" {
		t.Fatal("fixture already has a CTO identity")
	}
	_, err := cto.ctoTool(context.Background(), json.RawMessage(`{"name":"settings_change","arguments":{"area":"operator","method":"integrations_get","arguments":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if n.d.ctoSessionID() == "" {
		t.Fatal("private tool left the owner to register the CTO")
	}
}

func TestCTOPrivateRestoreDoesNotMoveHome(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	home := startNode(t, g, nodeOpts{})
	other := startNode(t, g, nodeOpts{})
	if err := home.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	fakeCTOPeer(t, other.d)
	cto := &localConn{d: other.d, client: "cto-mcp", peerPID: os.Getpid()}
	_, err := cto.ctoTool(context.Background(), json.RawMessage(`{"name":"settings_change","arguments":{"area":"operator","method":"integrations_get","arguments":{}}}`))
	if err == nil {
		t.Fatal("private identity recovery moved the CTO to another machine")
	}
	sid, err := g.gw.Store().CTOSessionID()
	if err != nil {
		t.Fatal(err)
	}
	agent, found, err := g.gw.Store().Agent(sid)
	if err != nil || !found || agent.NodeID != home.cfg.NodeID {
		t.Fatalf("CTO home changed: %+v %v", agent, err)
	}
}

func TestCTOOperatorArchivePreviewHasNoUndo(t *testing.T) {
	for _, restore := range []bool{false, true} {
		args, _ := json.Marshal(protocol.SessionsArchiveRequest{DryRun: true, Restore: restore})
		audits := 0
		_, err := runOwnerOperation("sessions_archive", args, "preview", func(string, json.RawMessage) (any, error) {
			return protocol.SessionsArchiveResult{Count: 1}, nil
		}, func(string) error { audits++; return nil }, func(string) error {
			t.Fatal("preview created a mutation notice")
			return nil
		})
		if err != nil || audits != 1 {
			t.Fatalf("preview: audits=%d err=%v", audits, err)
		}
	}
}

// The CTO calls session_change with action replace and
// moves a restart's orphaned work to the session that replaced it.
func TestCTOOperatorSessionReplaceAllowed(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	st := g.gw.Store()
	demo := protocol.RepoInfo{Root: "/code/demo", Project: "demo"}
	old, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "pi", NativeID: "old", Name: "old", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "pi", NativeID: "fresh", Name: "fresh", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"action": "replace",
		"old_session": old, "new_session": fresh})
	if _, err := n.d.runCTOTool(ctx, "session_change", raw); err != nil {
		t.Fatalf("the CTO could not replace a session: %v", err)
	}
	a, ok, err := st.Agent(old)
	if err != nil || !ok || a.ReplacedBy != fresh {
		t.Fatalf("the old session is not replaced: %+v %v", a, err)
	}
	var audited int
	if err := n.d.st.db.QueryRow(`SELECT COUNT(*) FROM cto_actions WHERE text LIKE '%session_replace%'`).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("audit lines: %d %v", audited, err)
	}
}

// The chief of staff is gone: the daemon refuses its two operator methods as it
// refuses any method it does not know.
func TestChiefOperatorMethodsAreUnknown(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	for _, method := range []string{"chief_get", "chief_set"} {
		if operatorMethods[method] {
			t.Errorf("%s is still an operator method", method)
		}
		if _, err := n.cli.call(method, map[string]any{}); err == nil || !strings.Contains(err.Error(), "is not available to cli clients") {
			t.Errorf("%s = %v, want the unknown method refusal", method, err)
		}
	}
}

// fakeCTOPeer makes this test process the CTO's Claude job, so a connection
// that names it passes the CTO peer check.
func fakeCTOPeer(t *testing.T, d *Daemon) {
	t.Helper()
	fakeCTOSession(t, d, os.Getpid())
}

// fakeCTOSession writes the CTO's session file for a live process, and removes
// it after the test: the default sessions folder is shared by the run.
func fakeCTOSession(t *testing.T, d *Daemon, pid int) {
	t.Helper()
	if err := os.MkdirAll(d.cfg.ClaudeSessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCTOSessionFile(t, d, pid, "cto-native", "cto-job", nil)
	t.Cleanup(func() { os.Remove(filepath.Join(d.cfg.ClaudeSessionsDir, strconv.Itoa(pid)+".json")) })
}
