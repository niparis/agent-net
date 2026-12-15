package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestMergerStartStopByCTO(t *testing.T) {
	for _, tc := range []struct{ remote, optional bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		remote := tc.remote
		t.Run(map[bool]string{false: "local", true: "remote"}[remote]+map[bool]string{false: "-default", true: "-optional"}[tc.optional], func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			caller := startClaudeNode(t, g, shortSet)
			target := caller
			if remote {
				target = startClaudeNode(t, g, shortSet)
			}
			repo := newRepo(t, "garden")
			target.register(t, repo)
			trustClaudeFolder(t, repo)
			t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", target.sessions)
			if tc.optional {
				if _, err := g.gw.Store().WriteSettings([]protocol.SettingsChange{{Key: "delivery.tests_before_merge", Level: "repo", Scope: "garden", Value: json.RawMessage(`"optional"`)}}, "owner", "test disabled tests"); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			args, _ := json.Marshal(map[string]any{"action": "merger_start", "project": "garden", "node_id": target.d.NodeID()})
			started := ctoStartNow(t, caller.d, "session_change", args)
			t.Cleanup(func() {
				raw, _ := os.ReadFile(filepath.Join(started.Path, "fake-claude.json"))
				var rec fakeClaudeRecord
				if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
					syscall.Kill(-rec.Pgid, syscall.SIGKILL)
				}
			})
			eventually(t, "merger registration", func() bool {
				var err error
				started, err = caller.d.sessionStartGet(ctx, started.ID)
				if err != nil {
					t.Fatal(err)
				}
				if started.Status == "failed" {
					t.Fatalf("start=%+v", started)
				}
				return started.Status == "started"
			})
			a, ok, err := g.gw.Store().Agent(started.SessionID)
			if err != nil || !ok || a.Type != "merger" || a.Profile.Name != "garden merger" || a.NodeID != target.d.NodeID() {
				t.Fatalf("merger=%+v ok=%v err=%v", a, ok, err)
			}
			graph, err := g.gw.Store().Graph()
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"accepts", "tests", "merges"} {
				want := "/delivery/merger"
				if kind == "accepts" {
					want = "/delivery/caller"
				}
				found := false
				for _, edge := range graph.Edges {
					if edge.To == "garden" && edge.Kind == kind && edge.From == want {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing %s owner %s", kind, want)
				}
			}
			rec := readClaude(t, started.Path)
			if argValue(rec.Args, "--name") != "garden merger" || argValue(rec.Args, "--model") != "claude-opus-5-5" || rec.Args[len(rec.Args)-1] != MergerFirstMessage {
				t.Fatalf("args=%v", rec.Args)
			}
			if env, _ := rec.Settings["env"].(map[string]any); len(env) != 1 || env["PATH"] != target.d.sessionSearchPATH() {
				t.Fatalf("merger session environment = %v, want only the session PATH", env)
			}
			if started.EnterPlan != nil {
				t.Fatalf("merger opened a view: %+v", started.EnterPlan)
			}
			raw, err := target.d.call(ctx, "merger.plan", map[string]string{"project": "garden"})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"needs_default":true`) {
				t.Fatalf("pipeline still off: %s", raw)
			}
			args, _ = json.Marshal(map[string]any{"action": "merger_stop", "project": "garden", "node_id": target.d.NodeID()})
			if _, err := ctoRunNow(ctx, caller.d, "session_change", args); err != nil {
				t.Fatal(err)
			}
			a, _, err = g.gw.Store().Agent(started.SessionID)
			if err != nil || a.Type != "agent" {
				t.Fatalf("stop=%+v err=%v", a, err)
			}
			graph, err = g.gw.Store().Graph()
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"tests", "merges"} {
				found := false
				for _, edge := range graph.Edges {
					if edge.To == "garden" && edge.Kind == kind && edge.From == "/delivery/caller" {
						found = true
					}
				}
				if !found {
					t.Fatalf("stop did not return %s to caller", kind)
				}
			}
		})
	}
}

// A merger session gets no environment variable that agent-net added. The
// factory must not know a project's language or build tool.
func TestMergerSessionAddsNoEnvironment(t *testing.T) {
	d := &Daemon{}
	d.cfg.StateDir = t.TempDir()
	d.cfg.testGatewayCall = func(_ context.Context, _ string, _ any) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}
	folder := filepath.Join(d.cfg.StateDir, "mergers", "garden")
	spec, _ := d.claudeResumeSpec(protocol.AgentView{SessionID: "s-merger", Type: "merger", NativeID: "n1", Cwd: folder})
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if spec.Settings != "" {
		if err := json.Unmarshal([]byte(spec.Settings), &settings); err != nil {
			t.Fatal(err)
		}
	}
	if len(settings.Env) != 0 {
		t.Fatalf("merger session environment = %v, want no variable agent-net added", settings.Env)
	}
}

func TestMergerCTORecipe(t *testing.T) {
	for _, text := range []string{"merger_start", "tester-merger", "a session that tests and merges", "ask which project"} {
		if !strings.Contains(ctoBrief, text) {
			t.Errorf("CTO recipe lacks %q", text)
		}
	}
}

// The merger owns the queue and the suite. A broken or flaky test on the
// default branch, and a slow suite, are its work, done through normal changes.
func TestMergerFirstMessageOwnsTheSuite(t *testing.T) {
	for _, rule := range []string{
		"getting ready changes tested and merged, fast and safe",
		"broken or flaky test is yours to fix",
		"slow suite is yours to make faster",
		"through a worker and a normal reviewed change",
		"A change's own failing test goes back to that change's author",
		"never write features to make a test pass",
	} {
		if !strings.Contains(protocol.MergerBrief, rule) {
			t.Errorf("missing %q", rule)
		}
	}
}

// The brief states what the merger owns and the safety lines. It does not
// stack procedure the model can work out from the step contracts and the tools.
func TestMergerFirstMessageIsShortAndSafetyOnly(t *testing.T) {
	for _, rule := range []string{
		"Never force-push, retag or delete tags",
		"Push only a tested tip",
		"Never delete, skip or loosen a test to make a run pass",
		"Never use the owner's checkout or another session's worktree",
		"Never commit build outputs, binaries or secrets",
		"hashes read from git",
		"to the CTO if it is your lead",
	} {
		if !strings.Contains(protocol.MergerBrief, rule) {
			t.Errorf("missing safety line %q", rule)
		}
	}
	for _, rule := range []string{
		"Claim test and merge step tasks",
		"Each step task includes its contract",
		"merge-batch-<n>",
		"--no-ff",
		"fields.tested_commit",
		"train mode",
		"bisect locally",
		"After-merge steps still require evidence",
		"Never sit idle",
		"A rejected or failed tool call",
		"You stop only when the owner says stop",
		"Ask the caller when a change is unclear",
		"Keep ordered files the project defines",
	} {
		if strings.Contains(protocol.MergerBrief, rule) {
			t.Errorf("procedure rule %q stayed", rule)
		}
	}
	if words := len(strings.Fields(protocol.MergerBrief)); words > 250 {
		t.Errorf("merger brief is %d words; keep the rules it can work out out of it", words)
	}
}

// A merger runs in its own git worktree under the daemon's state folder, never
// in the project's folder, where the lead and the owner run. Claude Code keys
// its memory by folder, so a shared folder shares memory (decision 0157).
func TestMergerRunsInItsOwnFolder(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "garden")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)
	ctx := context.WithValue(context.Background(), ctoActorKey{}, "cto")
	value, err := c.d.executeCTOAction(ctx, "merger_start", json.RawMessage(`{"project":"garden","folder":"worktree","branch":"hidden-branch","create":true}`))
	if err != nil {
		t.Fatal(err)
	}
	started := value.(protocol.StartedSession)
	want := filepath.Join(c.cfg.StateDir, "mergers", "garden")
	if started.Path != want || started.Path == repo || started.Branch == "hidden-branch" {
		t.Fatalf("merger folder: %+v, want %s", started, want)
	}
	common, err := gitOut(ctx, want, "rev-parse", "--path-format=absolute", "--git-common-dir")
	gitDir, _ := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	if resolved, _ := filepath.EvalSymlinks(common); err != nil || resolved != gitDir {
		t.Fatalf("merger folder is not a worktree of %s: %q %v", repo, common, err)
	}
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(want, "fake-claude.json"))
		var rec fakeClaudeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
			syscall.Kill(-rec.Pgid, syscall.SIGKILL)
		}
	})
	eventually(t, "merger started", func() bool {
		var err error
		started, err = c.d.sessionStartGet(ctx, started.ID)
		if err != nil {
			t.Fatal(err)
		}
		if started.Status == "failed" {
			t.Fatal(started.Error)
		}
		return started.Status == "started"
	})
	if _, err := os.Stat(filepath.Join(repo, "fake-claude.json")); !os.IsNotExist(err) {
		t.Fatal("the merger ran in the project folder")
	}
	// A second start reuses the same folder.
	dir, err := c.d.mergerFolder(ctx, repo, "garden")
	if err != nil || dir != want {
		t.Fatalf("second start: %q %v", dir, err)
	}
}
