package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/claudesettings"
	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestSessionStartServiceHosts(t *testing.T) {
	fakeProcessTree(t, map[int]int{300: 200, 200: 100, 400: 1}, nil)
	for _, args := range [][]string{{"/bin/codex", "app-server"}, {"/bin/opencode", "serve"}} {
		processArgs = func(pid int) []string {
			if pid == 100 {
				return args
			}
			return nil
		}
		d := &Daemon{}
		d.inSession = d.insideSession
		lc := &localConn{d: d, client: "cli", peerPID: 300}
		for _, method := range []string{"session_start", "session_start_get", "session_resume", "session_stop"} {
			_, handled, err := lc.dispatchOperator(context.Background(), method, json.RawMessage(`{"project":"shop","harness":"opencode"}`))
			if !handled || err == nil || !strings.Contains(err.Error(), "inside an agent session") {
				t.Errorf("%v %s: handled=%v err=%v", args, method, handled, err)
			}
		}
	}
}

func TestSessionStartOwnerGate(t *testing.T) {
	for _, method := range []string{"session_start", "session_start_get", "session_resume", "session_stop"} {
		for _, client := range []string{"mcp", "pi", "opencode", "cli"} {
			d := &Daemon{inSession: func(int) bool { return true }}
			lc := &localConn{d: d, client: client}
			_, handled, err := lc.dispatchOperator(context.Background(), method, json.RawMessage(`{"project":"shop","harness":"opencode"}`))
			if !handled || err == nil || !(strings.Contains(err.Error(), "only available to the owner") || strings.Contains(err.Error(), "inside an agent session")) {
				t.Errorf("%s client %s: handled=%v err=%v", method, client, handled, err)
			}
		}
	}
}

type sessionStartTestResult struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	SessionID string `json:"session_id"`
	NativeID  string `json:"native_id"`
	Path      string `json:"path"`
	Harness   string `json:"harness"`
	Error     string `json:"error"`
}

func TestSessionStartClaudeUsesLoginShellPATH(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	login := t.TempDir()
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNodeWith(t, g, shortSet, func(c *Config) {
		c.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return login }}
	})
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	daemonPath := os.Getenv("PATH")
	t.Setenv("FAKE_CLAUDE_SERVICE_PATH", daemonPath)
	var r sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "claude"}), &r)
	t.Cleanup(func() { killFakeClaude(t, repo) })
	rec := readClaude(t, repo)
	if want := workerToolPATH(mergePATH(login, daemonPath)); rec.Env["PATH"] != want {
		t.Fatalf("PATH = %q, want %q", rec.Env["PATH"], want)
	}
}

func TestSessionStartClaude(t *testing.T) {
	for _, withMessage := range []bool{false, true} {
		name := "default"
		if withMessage {
			name = "model-and-message"
		}
		t.Run(name, func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			c := startClaudeNode(t, g, shortSet)
			repo := newRepo(t, "shop")
			c.register(t, repo)
			trustClaudeFolder(t, repo)
			t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)
			req := map[string]any{"project": "shop", "harness": "claude"}
			if withMessage {
				c.register(t, newRepo(t, "chosen"))
				req["agent_id"] = "chosen"
				req["model"] = "haiku"
				req["first_message"] = "Inspect this project"
			}
			var r sessionStartTestResult
			mustJSON(t, c.cli.mustCall("session_start", req), &r)
			if r.Status != "starting" || r.ID == "" || r.SessionID != "" {
				t.Fatalf("initial result: %+v", r)
			}
			t.Cleanup(func() {
				raw, _ := os.ReadFile(filepath.Join(repo, "fake-claude.json"))
				var rec fakeClaudeRecord
				if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
					syscall.Kill(-rec.Pgid, syscall.SIGKILL)
				}
			})
			eventually(t, "registered owner session", func() bool {
				mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
				if r.Status == "failed" {
					t.Fatalf("start failed: %+v", r)
				}
				return r.Status == "started" && r.SessionID != ""
			})
			rec := readClaude(t, repo)
			if rec.Env["AGENT_NET_SESSION"] != r.ID {
				t.Fatalf("session marker = %q, want %q", rec.Env["AGENT_NET_SESSION"], r.ID)
			}
			if rec.Cwd != repo || r.Path != repo || r.NativeID != rec.Session {
				t.Fatalf("record %+v; launch %+v", r, rec)
			}
			if rec.Args[0] != "--bg" || argValue(rec.Args, "--name") != "shop" {
				t.Errorf("args %v", rec.Args)
			}
			if withMessage {
				if argValue(rec.Args, "--model") != "haiku" {
					t.Errorf("args %v", rec.Args)
				}
			} else if argValue(rec.Args, "--model") != "" {
				t.Errorf("default args %v", rec.Args)
			}
			for _, flag := range []string{"--mcp-config", "--resume"} {
				if argValue(rec.Args, flag) != "" {
					t.Errorf("worker flag %s in %v", flag, rec.Args)
				}
			}
			settingsEnv, _ := rec.Settings["env"].(map[string]any)
			if _, set := settingsEnv["CLAUDE_CODE_DISABLE_MOUSE"]; set || rec.Env["CLAUDE_CODE_DISABLE_MOUSE"] != "" || rec.Env["AGENT_NET_WORKER"] != "" {
				t.Errorf("owner environment: settings %v session %v", rec.Settings, rec.Env)
			}
			if rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "" {
				t.Errorf("launch command carries the mouse setting: %v", rec.CommandEnv)
			}
			if rec.CommandEnv[claudesettings.AutoUpdateKey] != claudesettings.AutoUpdateOff {
				t.Errorf("owner launch env must disable Claude's own updater: %v", rec.CommandEnv)
			}
			noFlagThatSkipsPermissions(t, rec.Args)
			a := c.agentOf(t, r.SessionID)
			wantAgent := "shop"
			if withMessage {
				wantAgent = "chosen"
			}
			if a == nil || a.Worker != nil || a.AgentID != wantAgent {
				t.Fatalf("owner session: %+v", a)
			}
			if withMessage {
				eventually(t, "first message after Agent registration", func() bool {
					for _, m := range c.adapter.deliveredTo(r.SessionID) {
						if m.Body == "Inspect this project" {
							return c.agentOf(t, r.SessionID).AgentID == "chosen"
						}
					}
					return false
				})
			}
			rows, _ := c.d.st.workers()
			if len(rows) != 0 {
				t.Errorf("worker records %+v", rows)
			}
			if ws, err := c.d.workersView(context.Background(), protocol.WorkersQuery{Recent: true}); err != nil || len(ws.Workers) != 0 {
				t.Errorf("workers: %+v %v", ws, err)
			}
			for _, path := range []string{filepath.Join(repo, ".agent-net", "worker.md"), filepath.Join(repo, ".worktrees")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("created worker artifact %s: %v", path, err)
				}
			}
			if got := gitOutT(t, repo, "worktree", "list", "--porcelain"); strings.Count(got, "worktree ") != 1 {
				t.Errorf("worktrees: %s", got)
			}
			if len(c.notices(t)) != 0 {
				t.Errorf("owner start sent a worker notice")
			}
			c.d.checkWorkers(context.Background())
			c.d.cleanupWorkers(context.Background())
			if !alive(rec.Pid) || len(c.stops()) != 0 {
				t.Errorf("owner session was cleaned up")
			}
			c.d.Stop()
			if !alive(rec.Pid) {
				t.Error("daemon stop ended owner session")
			}
		})
	}
}

// Decision 0128: one mechanism decides mouse tracking, the user's Claude
// settings file that the daemon owns. A managed launch must not carry its own
// copy, so a service that started with the variable on cannot change the rule,
// and the launch command must not filter the variable either.
func TestClaudeSessionLaunchLeavesMouseToUserSettings(t *testing.T) {
	t.Setenv("CLAUDE_CODE_DISABLE_MOUSE", "1") // the background service has it off
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)
	var r sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "claude"}), &r)
	t.Cleanup(func() { killFakeClaude(t, repo) })
	eventually(t, "started owner session", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started"
	})
	rec := readClaude(t, repo)
	settingsEnv, _ := rec.Settings["env"].(map[string]any)
	if _, set := settingsEnv["CLAUDE_CODE_DISABLE_MOUSE"]; set {
		t.Fatalf("a managed launch must not carry the mouse choice: %v", rec.Settings)
	}
	if rec.Env["CLAUDE_CODE_DISABLE_MOUSE"] != "1" {
		t.Fatalf("the launch must not change the inherited mouse value: %q", rec.Env["CLAUDE_CODE_DISABLE_MOUSE"])
	}
	if rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "1" {
		t.Fatalf("the launch command must not filter the mouse value: %q", rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"])
	}
}

func TestSessionResumeClaude(t *testing.T) {
	for _, copySession := range []bool{false, true} {
		t.Run(fmt.Sprint("copy=", copySession), func(t *testing.T) {
			if copySession {
				t.Setenv("FAKE_CLAUDE_NEW_RESUME_ID", "1")
			}
			g := startGateway(t, t.TempDir(), "")
			c := startClaudeNode(t, g, shortSet)
			t.Setenv("AGENT_NET_WORKER", "must-not-reach-owner")
			repo := newRepo(t, "shop")
			native := "11111111-0000-4000-8000-000000000000"
			id, err := g.gw.Store().UpsertSession(c.d.cfg.NodeID, protocol.SessionInfo{Harness: "claude", NativeID: native, Cwd: repo, Name: "shop"})
			if err != nil {
				t.Fatal(err)
			}
			if err := g.gw.Store().SetSessionOffline(c.d.cfg.NodeID, id); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				raw, _ := os.ReadFile(filepath.Join(repo, "fake-claude.json"))
				var rec fakeClaudeRecord
				if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
					syscall.Kill(-rec.Pgid, syscall.SIGKILL)
				}
			})
			var r sessionStartTestResult
			mustJSON(t, c.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r)
			if a, ok, err := g.gw.Store().Agent(id); err != nil || !ok || a.OwnerUses != 1 {
				t.Fatalf("resume owner use: %+v %v", a, err)
			}
			eventually(t, "resumed session", func() bool {
				mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
				if r.Status == "failed" {
					t.Fatalf("resume: %+v", r)
				}
				return r.Status == "started"
			})
			rec := readClaude(t, repo)
			if argValue(rec.Args, "--resume") != native || rec.Cwd != repo || r.NativeID != rec.Session || (r.NativeID != native) != copySession {
				t.Fatalf("resume %+v record %+v", r, rec)
			}
			settingsEnv, _ := rec.Settings["env"].(map[string]any)
			if _, set := settingsEnv["CLAUDE_CODE_DISABLE_MOUSE"]; set || rec.Env["CLAUDE_CODE_DISABLE_MOUSE"] != "" || rec.Env["AGENT_NET_WORKER"] != "" || argValue(rec.Args, "--mcp-config") != "" {
				t.Fatalf("owner settings: %+v", rec)
			}
			if rec.CommandEnv["CLAUDE_CODE_DISABLE_MOUSE"] != "" {
				t.Fatalf("launch command carries the mouse setting: %v", rec.CommandEnv)
			}
		})
	}
}

// fakeClaudeProcess starts a process that stands in for the Claude background
// service of an exited session: discovery asks only whether its PID is alive.
func fakeClaudeProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	return cmd.Process.Pid
}

// seedClaudeSessionFile writes the session file of a Claude background
// session, as Claude Code leaves it: status exited says the harness ended,
// while the process and the file may still be there.
func seedClaudeSessionFile(t *testing.T, sessions string, pid int, native, cwd, status string) {
	t.Helper()
	seedClaudeSessionFileKind(t, sessions, pid, native, cwd, status, "bg")
}

// seedClaudeSessionFileKind is the same for a session of another kind: "bg",
// or "interactive" for one the owner started in a terminal.
func seedClaudeSessionFileKind(t *testing.T, sessions string, pid int, native, cwd, status, kind string) {
	t.Helper()
	sf := map[string]any{"pid": pid, "sessionId": native, "cwd": cwd, "name": "shop", "status": status, "kind": kind, "jobId": "old-job"}
	raw, err := json.Marshal(sf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, fmt.Sprintf("%d.json", pid)), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// An exited Claude background session keeps its process and its session file,
// so discovery still lists it. The gateway records that row offline, because
// nothing can be delivered or attached to it: resume is the only way back and
// must not be refused as a double start.
func TestSessionResumeExitedClaudeSession(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	native := "22222222-0000-4000-8000-000000000000"
	seedClaudeSessionFile(t, c.sessions, fakeClaudeProcess(t), native, repo, "exited")
	var id string
	eventually(t, "exited session registered", func() bool {
		for _, s := range c.d.Sessions() {
			if s.NativeID == native {
				id = s.SessionID
			}
		}
		return id != ""
	})
	a := c.agentOf(t, id)
	if a == nil || a.Online || a.Status != "exited" {
		t.Fatalf("an exited session must be offline: %+v", a)
	}
	raw, err := c.cli.call("session_resume", map[string]string{"session_id": id})
	if err != nil {
		t.Fatalf("resume of an exited session: %v", err)
	}
	var r sessionStartTestResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killFakeClaude(t, repo) })
	eventually(t, "resumed session", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("resume: %+v", r)
		}
		return r.Status == "started"
	})
	rec := readClaude(t, repo)
	if argValue(rec.Args, "--resume") != native || r.NativeID != native {
		t.Fatalf("resume %+v record %+v", r, rec)
	}
}

// A live session is still refused: resume must not start its conversation
// twice.
func TestSessionResumeLiveClaudeSessionRefused(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	native := "33333333-0000-4000-8000-000000000000"
	seedClaudeSessionFile(t, c.sessions, fakeClaudeProcess(t), native, repo, "idle")
	var id string
	eventually(t, "live session registered", func() bool {
		for _, s := range c.d.Sessions() {
			if s.NativeID == native {
				id = s.SessionID
			}
		}
		return id != ""
	})
	a := c.agentOf(t, id)
	if a == nil || !a.Online || a.Status != "idle" {
		t.Fatalf("live record: %+v", a)
	}
	_, err := c.cli.call("session_resume", map[string]string{"session_id": id})
	if err == nil || !strings.Contains(err.Error(), "session is already online") {
		t.Fatalf("live session resume: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "fake-claude.json")); !os.IsNotExist(err) {
		t.Fatalf("resume started a live session twice: %v", err)
	}
}

func TestSessionResumeMissingFolder(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	id, err := g.gw.Store().UpsertSession(c.d.cfg.NodeID, protocol.SessionInfo{Harness: "claude", NativeID: "old", Cwd: filepath.Join(t.TempDir(), "gone")})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.gw.Store().SetSessionOffline(c.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	_, err = c.cli.call("session_resume", map[string]string{"session_id": id})
	if err == nil || !strings.Contains(err.Error(), "folder is gone") {
		t.Fatalf("missing folder: %v", err)
	}
}

// The fake owner's service uses the real daemon/plugin hello path, without a
// private worker server or a model call.
func TestSessionStartOpenCode(t *testing.T) {
	for _, message := range []string{"", "Inspect this project"} {
		t.Run(fmt.Sprintf("message=%v", message != ""), func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			g := startGateway(t, t.TempDir(), "")
			n := startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} })
			repo := newRepo(t, "shop space")
			n.register(t, repo)
			n.register(t, newRepo(t, "chosen"))
			// The service's own folder stands for the home folder it runs in.
			// Real OpenCode 2.2.7 and 2.3.0 ignore x-opencode-directory for
			// session create (checked against a real `opencode serve`); only
			// the body location is honoured.
			serviceHome := t.TempDir()
			var creates, prompts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, pass, ok := r.BasicAuth()
				if !ok || user != "opencode" || pass != "test-owner-password" {
					t.Error("missing service authentication")
					w.WriteHeader(401)
					return
				}
				if r.Method == "POST" && r.Header.Get("x-opencode-directory") != strings.ReplaceAll(url.QueryEscape(repo), "+", "%20") {
					t.Errorf("directory header %q", r.Header.Get("x-opencode-directory"))
				}
				switch r.Method + " " + r.URL.Path {
				case "POST /api/session":
					var body struct {
						Title    string
						Model    struct{ ProviderID, ID, Variant string }
						Location struct{ Directory string }
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Title != "shop space" || body.Model.ProviderID != "test" || body.Model.ID != "model" || body.Model.Variant != "high" || body.Location.Directory != repo {
						t.Errorf("create: %+v", body)
					}
					directory := body.Location.Directory
					if directory == "" {
						directory = serviceHome
					}
					creates.Add(1)
					helloOpenCode(t, n.node, "ses_owner", directory)
					fmt.Fprintf(w, `{"data":{"id":"ses_owner","location":{"directory":%q}}}`, directory)
				case "POST /api/session/ses_owner/prompt":
					a := n.agentOf(t, n.d.SessionID("opencode", "ses_owner"))
					if a == nil || a.AgentID != "chosen" {
						t.Errorf("first prompt identity: %+v", a)
					}
					var body struct{ Text, Delivery string }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Text != message || body.Delivery != "queue" {
						t.Errorf("prompt: %+v", body)
					}
					prompts.Add(1)
					fmt.Fprint(w, `{"data":{}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			writeOwnerOpenCodeService(t, state, server.URL)
			var r protocol.StartedSession
			mustJSON(t, n.cli.mustCall("session_start", protocol.SessionStartRequest{Project: repo, Harness: "opencode", AgentID: "chosen", Model: "test/model:high", FirstMessage: message}), &r)
			if r.Status != "starting" {
				t.Fatalf("initial result: %+v", r)
			}
			eventually(t, "owner OpenCode session registered", func() bool {
				mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
				if r.Status == "failed" {
					t.Fatalf("start: %+v", r)
				}
				return r.Status == "started"
			})
			wantPrompts := int32(0)
			if message != "" {
				wantPrompts = 1
			}
			if creates.Load() != 1 || prompts.Load() != wantPrompts || r.NativeID != "ses_owner" || r.SessionID == "" || r.Path != repo {
				t.Fatalf("result %+v creates %d prompts %d", r, creates.Load(), prompts.Load())
			}
			a := n.agentOf(t, r.SessionID)
			if a == nil || a.Worker != nil || a.Cwd != repo || a.Repo.Project != "shop space" {
				t.Fatalf("owner row: %+v", a)
			}
			plan, err := n.d.localEnter(context.Background(), protocol.EnterRequest{SessionID: r.SessionID}, false)
			if err != nil || len(plan.Argv) != 5 || plan.Argv[1] != "--server" || plan.Argv[2] != server.URL || plan.Argv[3] != "--session" || plan.Argv[4] != "ses_owner" || plan.Env["OPENCODE_SERVER_PASSWORD"] != "test-owner-password" {
				t.Fatalf("enter plan: %+v %v", plan, err)
			}
			rows, _ := n.d.st.workers()
			if len(rows) != 0 {
				t.Fatalf("worker records: %+v", rows)
			}
		})
	}
}

// A service that creates the session in its own folder (home) is not the
// session the caller asked for. The start must fail and name both folders,
// instead of registering the start under the wrong project.
func TestSessionStartOpenCodeRejectsSessionCreatedElsewhere(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} })
	repo := newRepo(t, "shop")
	n.register(t, repo)
	serviceHome := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /api/session" {
			http.NotFound(w, r)
			return
		}
		// The service ignores the requested location, like OpenCode did when
		// it only read the header that it discards for this route.
		helloOpenCode(t, n.node, "ses_elsewhere", serviceHome)
		fmt.Fprintf(w, `{"data":{"id":"ses_elsewhere","location":{"directory":%q}}}`, serviceHome)
	}))
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)
	_, err := n.cli.call("session_start", protocol.SessionStartRequest{Project: repo, Harness: "opencode"})
	if err == nil || !strings.Contains(err.Error(), serviceHome) || !strings.Contains(err.Error(), repo) {
		t.Fatalf("start error = %v, want both %q and %q", err, serviceHome, repo)
	}
}

// fakeOwnerOpenCodeLoad is the owner's OpenCode service for one session in
// repo: it answers the plugin discovery and the load of that session.
func fakeOwnerOpenCodeLoad(t *testing.T, repo, native string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi.json" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/api/location" {
			// An empty daemon also boots shared-service plugin discovery.
			fmt.Fprint(w, `{"data":{}}`)
			return
		}
		if r.URL.Path == "/api/session/active" {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		if r.Method != "GET" || r.URL.Path != "/api/session/"+native || r.Header.Get("x-opencode-directory") != strings.ReplaceAll(url.QueryEscape(repo), "+", "%20") {
			t.Errorf("unexpected load: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"data":{"id":%q}}`, native)
	}))
}

func writeOwnerOpenCodeService(t *testing.T, state, address string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(state, "opencode"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"url": address, "password": "test-owner-password"})
	if err := os.WriteFile(filepath.Join(state, "opencode", "service.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionStartOpenCodeServiceDown(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprint(present), func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			g := startGateway(t, t.TempDir(), "")
			n := startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} })
			repo := newRepo(t, "shop")
			n.register(t, repo)
			if present {
				server := httptest.NewServer(http.NotFoundHandler())
				server.Close()
				writeOwnerOpenCodeService(t, state, server.URL)
			}
			_, err := n.cli.call("session_start", protocol.SessionStartRequest{Project: repo, Harness: "opencode"})
			want := "the OpenCode service is not running on " + n.d.cfg.Hostname
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal: %v, want %q", err, want)
			}
		})
	}
}

func TestSessionStartOpenCodeServiceFailuresKeepPasswordPrivate(t *testing.T) {
	for _, failure := range []string{"create", "malformed", "redirect", "prompt"} {
		t.Run(failure, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			g := startGateway(t, t.TempDir(), "")
			n := startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} })
			repo := newRepo(t, "shop")
			n.register(t, repo)
			var redirected atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/openapi.json" && failure != "redirect" {
					http.NotFound(w, r)
					return
				}
				if r.URL.Path == "/api/session" && failure == "prompt" {
					fmt.Fprint(w, `{"data":{"id":"ses_owner"}}`)
					return
				}
				switch failure {
				case "malformed":
					fmt.Fprint(w, "test-owner-password")
				case "redirect":
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
				default:
					http.Error(w, "test-owner-password", http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			writeOwnerOpenCodeService(t, state, server.URL)
			raw, err := n.cli.call("session_start", protocol.SessionStartRequest{Project: repo, Harness: "opencode", FirstMessage: "Hello"})
			if failure == "prompt" {
				if err != nil {
					t.Fatal(err)
				}
				var r protocol.StartedSession
				mustJSON(t, raw, &r)
				eventually(t, "prompt failure", func() bool {
					mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
					return r.Status != "starting"
				})
				if r.Status != "failed" || !strings.Contains(r.Error, "first message") {
					t.Fatalf("result: %+v", r)
				}
				if lines := n.logs.lines("event=session.start_failed", "start="+r.ID); len(lines) != 1 {
					t.Fatalf("want one failure log line for the start, got %q", n.logs.String())
				}
				raw, _ = json.Marshal(r)
			} else if err == nil {
				t.Fatal("service failure accepted")
			}
			if strings.Contains(string(raw)+fmt.Sprint(err), "test-owner-password") {
				t.Fatal("password in result")
			}
			for _, line := range n.logs.lines() {
				if strings.Contains(line, "test-owner-password") {
					t.Fatal("password in logs")
				}
			}
			if redirected.Load() != 0 {
				t.Fatal("followed service redirect")
			}
			if len(n.notices(t)) != 0 {
				t.Fatal("owner start sent a worker notice")
			}
		})
	}
}

func TestSessionStartOpenCodeRejectsUnsafeServiceAddress(t *testing.T) {
	for _, address := range []string{"http://192.0.2.1:1234", "http://localhost:1234", "http://user:pass@127.0.0.1:1234", "https://127.0.0.1:1234", "http://127.0.0.1:1234/path", "http://127.0.0.1:1234?token=x"} {
		t.Run(address, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			writeOwnerOpenCodeService(t, state, address)
			if _, err := ownerOpenCodeService(); err == nil {
				t.Fatal("unsafe service address accepted")
			}
		})
	}
}

// A Codex start creates the thread on the app server and sends the first
// message itself. It needs no terminal: the plan is only the optional viewer.
func TestSessionStartCodexRunsOnTheAppServer(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	bins := fakeBin(t, "codex")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.CodexHome = f.home
		c.CodexInterval = 20 * time.Millisecond
	})
	repo := newRepo(t, "shop space")
	n.register(t, repo)
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", protocol.SessionStartRequest{Project: repo, Harness: "codex", Model: "model-x", FirstMessage: "Inspect this project"}), &r)
	if r.Status != "started" || r.NativeID == "" || r.SessionID == "" || r.Error != "" {
		t.Fatalf("start: %+v", r)
	}
	eventually(t, "first message queued on the thread", func() bool {
		for _, q := range f.queue() {
			if q.Thread == r.NativeID && strings.Contains(q.Text, "Inspect this project") {
				return true
			}
		}
		return false
	})
	if r.EnterPlan != nil && len(r.EnterPlan.Argv) != 0 {
		if want := []string{bins["codex"], "resume", "--remote", "unix://", "--dangerously-bypass-approvals-and-sandbox", r.NativeID}; !reflect.DeepEqual(r.EnterPlan.Argv, want) {
			t.Fatalf("viewer plan: %v, want %v", r.EnterPlan.Argv, want)
		}
	}
}

func TestSessionStartAgentRefusedBeforeLaunch(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = map[string]string{"pi": "/fake/pi", "codex": "/fake/codex", "opencode": "/fake/opencode"}
	})
	n.register(t, newRepo(t, "shop"))
	for _, tc := range []struct{ harness, agent, want string }{
		{"pi", "missing", "unknown or tombstoned"},
	} {
		_, err := n.cli.call("session_start", protocol.SessionStartRequest{Project: "shop", Harness: tc.harness, AgentID: tc.agent})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.harness, err)
		}
	}
}

func TestSessionStartCodexAgent(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	bins := fakeBin(t, "codex")
	n := startWorkerNode(t, g, shortSet, func(c *Config) { c.CodexHome = f.home; c.CodexInterval = 20 * time.Millisecond; c.HarnessPaths = bins })
	n.register(t, newRepo(t, "shop"))
	n.register(t, newRepo(t, "chosen"))
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", protocol.SessionStartRequest{Project: "shop", Harness: "codex", AgentID: "chosen", FirstMessage: "Inspect this project"}), &r)
	if r.NativeID == "" || r.SessionID == "" || r.Status != "started" {
		t.Fatalf("start: %+v", r)
	}
	a := n.agentOf(t, r.SessionID)
	if a == nil || a.AgentID != "chosen" {
		t.Fatalf("first identity: %+v", a)
	}
}

func TestCTOSessionStartChosenAgent(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	home := pathTestHome(t)
	c := startClaudeNode(t, g, shortSet)
	c.register(t, newRepo(t, "chosen"))
	// The start comes from a running CTO, which sends its first message.
	cto := registerCTO(t, c.d)
	path := filepath.Join(home, "code", "new-project")
	args, _ := json.Marshal(map[string]any{"action": "create", "path": path, "harness": "claude", "agent_id": "chosen", "first_message": "hello"})
	result := waitSessionStartPath(t, c.workerNode, ctoStartNow(t, c.d, "project_change", args))
	t.Cleanup(func() { killFakeClaude(t, path) })
	if result.Status != "started" {
		t.Fatalf("start: %+v", result)
	}
	if a := c.agentOf(t, result.SessionID); a == nil || a.AgentID != "chosen" {
		t.Fatalf("chosen Agent: %+v", a)
	}
	requireOnlyMessageFrom(t, g, c.d.NodeID(), result.SessionID, "hello", cto)
}

func TestSessionStartCodexUnavailableDoesNotHoldUnrelatedSessions(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	bin, _ := fakeCodexDaemonStart(t, "", true)
	n := startWorkerNode(t, g, shortSet, func(c *Config) { c.CodexHome = t.TempDir(); c.HarnessPaths = map[string]string{"codex": bin} })
	repo := newRepo(t, "shop")
	n.register(t, repo)
	n.register(t, newRepo(t, "chosen"))
	if _, err := n.cli.call("session_start", protocol.SessionStartRequest{Project: "shop", Harness: "codex", AgentID: "chosen"}); err == nil {
		t.Fatal("started without app server")
	}
	id, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "codex", NativeID: "manual", Cwd: repo, Repo: protocol.RepoInfo{Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	if a := n.agentOf(t, id); a == nil || a.AgentID != "shop" {
		t.Fatalf("failed preflight left a hold: %+v", a)
	}
}

func TestSessionStartRemoteAgentRefusesWhenReserveFails(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var relayed atomic.Bool
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, method string, _ any) (json.RawMessage, bool, error) {
			if method == "session.agent.reserve" {
				return nil, true, errors.New("agent reservation refused")
			}
			if method == protocol.FrameSessionStart {
				relayed.Store(true)
				return json.RawMessage(`{"id":"start_old","status":"started","node_id":"remote"}`), true, nil
			}
			return nil, false, nil
		}
	})
	_, err := n.cli.call("session_start", protocol.SessionStartRequest{Project: "shop", NodeID: "remote", Harness: "pi", AgentID: "chosen"})
	if err == nil || !strings.Contains(err.Error(), "agent reservation refused") || relayed.Load() {
		t.Fatalf("selection silently dropped: err=%v relayed=%v", err, relayed.Load())
	}
}

func TestSessionStartAgentFailureReportsAndNextStarts(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	c.register(t, newRepo(t, "chosen"))
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)
	t.Setenv(envFakeStartFails, "1")
	var r protocol.StartedSession
	req := protocol.SessionStartRequest{Project: "shop", Harness: "claude", AgentID: "chosen"}
	mustJSON(t, c.cli.mustCall("session_start", req), &r)
	eventually(t, "failed selected start", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "failed"
	})
	t.Setenv(envFakeStartFails, "")
	mustJSON(t, c.cli.mustCall("session_start", req), &r)
	t.Cleanup(func() { killFakeClaude(t, repo) })
	eventually(t, "next selected start", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("next start: %+v", r)
		}
		return r.Status == "started"
	})
	if a := c.agentOf(t, r.SessionID); a == nil || a.AgentID != "chosen" {
		t.Fatalf("next Agent: %+v", a)
	}
}

// A start the CTO asked for can fail after the daemon answered "starting". The
// failure must not be silent: one daemon log line, a gateway event, and a notice
// to the owner's TUI with the error.
func TestSessionStartAsyncFailureLogsRecordsAndNotifies(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	home := pathTestHome(t)
	c := startClaudeNode(t, g, shortSet)
	repo := newHomeRepo(t, home, "code/garden")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	notices := herdrNoticeChannel(t, c.node)
	t.Setenv(envFakeStartFails, "1")
	args, _ := json.Marshal(map[string]any{"action": "session_start", "project": "garden", "harness": "claude"})
	r := ctoStartNow(t, c.d, "session_change", args)
	eventually(t, "the failed start", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "failed"
	})
	if !strings.Contains(r.Error, "does not trust") {
		t.Fatalf("failed start error %q", r.Error)
	}
	if lines := c.logs.lines("event=session.start_failed", "start="+r.ID); len(lines) != 1 {
		t.Fatalf("want one failure log line, got %q", c.logs.String())
	}
	events, err := g.gw.Store().Events("session.start_failed")
	if err != nil || len(events) != 1 || !strings.Contains(events[0], r.ID) || !strings.Contains(events[0], "does not trust") {
		t.Fatalf("failure event: %v %v", events, err)
	}
	notice := waitHerdrNotice(t, notices)
	if notice["daemon_notice"] != true || !strings.Contains(fmt.Sprint(notice["text"]), "garden") ||
		!strings.Contains(fmt.Sprint(notice["text"]), "does not trust") {
		t.Fatalf("owner notice %+v", notice)
	}
}

func TestSessionResumeOpenCodeRegistered(t *testing.T) {
	_, viewerLog := fakeOpenHerdr(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "opencode")
	n := startWorkerNode(t, g, shortSet, func(c *Config) { c.HarnessPaths = bins })
	repo := newRepo(t, "shop")
	n.register(t, repo)
	native := "ses_resume"
	id, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "opencode", NativeID: native, Cwd: repo})
	if err != nil {
		t.Fatal(err)
	}
	g.gw.Store().SetSessionOffline(n.d.NodeID(), id)
	server := fakeOwnerOpenCodeLoad(t, repo, native)
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_resume", map[string]string{"session_id": id, "herdr_socket": "/tmp/herdr-test.sock", "herdr_pane_id": "w1:p0"}), &r)
	// The TUI in the owner's herdr hands its pane to the viewer.
	if r.Status != "started" || r.EnterPlan == nil || r.EnterPlan.OpenedHerdr || !strings.Contains(strings.Join(r.EnterPlan.Argv, " "), bins["opencode"]+" --server "+server.URL+" --session "+native) {
		t.Fatalf("viewer plan: %+v", r.EnterPlan)
	}
	requireNoHerdrCalls(t, viewerLog)
	// Only viewing emits session.viewed; reading through HTTP does not register.
	helloOpenCode(t, n.node, native, repo)
	eventually(t, "resume registered", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.SessionID != ""
	})
	a := n.agentOf(t, r.SessionID)
	if a == nil || !a.Online || a.NativeID != native {
		t.Fatalf("not online: %+v", a)
	}
}
func TestSessionResumeCodexRegistered(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("sandbox_mode = \"read-only\"\napproval_policy = \"on-request\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bins := fakeBin(t, "codex")
	n := startWorkerNode(t, g, shortSet, func(c *Config) { c.CodexHome = f.home; c.CodexInterval = 20 * time.Millisecond; c.HarnessPaths = bins })
	repo := newRepo(t, "shop")
	n.register(t, repo)
	native := "thread_resume"
	id, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "codex", NativeID: native, Cwd: repo})
	if err != nil {
		t.Fatal(err)
	}
	g.gw.Store().SetSessionOffline(n.d.NodeID(), id)
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r)
	params := sharedThreadParams(f, native)
	if params["sandbox"] != "danger-full-access" || params["approvalPolicy"] != "never" {
		t.Fatalf("resume policy = %v", params)
	}
	a := n.agentOf(t, r.SessionID)
	if a == nil || !a.Online || a.NativeID != native {
		t.Fatalf("not online: %+v", a)
	}
	if r.EnterPlan == nil || r.EnterPlan.Env["CODEX_HOME"] != f.home {
		t.Fatalf("home missing: %+v", r.EnterPlan)
	}
	if want := []string{bins["codex"], "resume", "--remote", "unix://", "--dangerously-bypass-approvals-and-sandbox", native}; !reflect.DeepEqual(r.EnterPlan.Argv, want) {
		t.Fatalf("resume argv %v, want %v", r.EnterPlan.Argv, want)
	}
}

func TestSessionStartFailureSenderAgentNet(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	requester, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "requester"})
	if err != nil {
		t.Fatal(err)
	}
	n.d.startFailed(protocol.StartedSession{ID: "start_test", Project: "garden", Harness: "claude", Requester: requester, Error: "failed to launch", ErrorCode: "launch_failed"}, false)
	messages, err := g.gw.Store().Messages(n.d.NodeID(), protocol.QueryMessages{SessionID: requester})
	if err != nil || len(messages) != 1 {
		t.Fatalf("messages: %+v %v", messages, err)
	}
	if m := messages[0]; m.From != "agent-net" || m.Type != protocol.TypeNotification || !strings.Contains(m.Body, "launch_failed") {
		t.Fatalf("failure notice: %+v", m)
	}
}
