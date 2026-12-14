package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// opsRoleSpec is a role that is not the CTO: the agent profile, full power
// and its own prompt and folder.
func opsRoleSpec(d *Daemon) roleSpec {
	return roleSpec{Name: "ops", MCPProfile: toolcatalog.RoleAgent, FullPower: true, InitialPrompt: "You run ops.",
		Folder: func() string { return filepath.Join(d.cfg.StateDir, "ops") }}
}

// opsCodexServer keeps the ops role's Codex session in a private app server
// on the shared engine. Its record, lock and stored thread are its own.
func opsCodexServer(d *Daemon) (codexRoleServer, *string) {
	stored := new(string)
	return codexRoleServer{
		Dir:       filepath.Join(d.cfg.StateDir, "ops", "codex"),
		Label:     "ops Codex",
		LogPrefix: "ops",
		Spec:      func(context.Context) roleSpec { return opsRoleSpec(d) },
		State:     &codexRoleRuntime{},
		Mu:        &sync.Mutex{},
		Thread: codexRoleThread{
			Stored:  func() (string, error) { return *stored, nil },
			Started: func(id string) error { *stored = id; return nil },
		},
	}, stored
}

// opsOpenCodeServer keeps the ops role's OpenCode session in a private server
// on the shared engine. cleared counts the times the engine forgot it.
func opsOpenCodeServer(d *Daemon) (openCodeRoleServer, *int) {
	cleared := new(int)
	return openCodeRoleServer{
		Label:     "ops OpenCode",
		LogPrefix: "ops",
		Spec:      func() roleSpec { return opsRoleSpec(d) },
		State:     &openCodeRoleRuntime{},
		Mu:        &sync.Mutex{},
		Cleared:   func() { *cleared++ },
	}, cleared
}

// killRoleServer ends a server process as a crash would and waits until its
// reaper has seen the exit.
func killRoleServer(t *testing.T, mu *sync.Mutex, pid int64, running func() bool) {
	t.Helper()
	if err := syscall.Kill(int(pid), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the reaper sees the crash", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return !running()
	})
}

func TestRoleCodexServerUsesLoginShellPATH(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	login := t.TempDir()
	n, _ := startCodexCTONode(t, func(c *Config) {
		c.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return login }}
	})
	daemonPath := os.Getenv("PATH")
	s, _ := opsCodexServer(n.d)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()
	_, _, _, err := n.d.startRoleCodex(ctx, s, "gpt-fake", true)
	if err != nil {
		t.Fatal(err)
	}
	defer n.d.stopRoleCodex(s, "test")
	rec := readCodex(t, s.Dir, func(r fakeCodexRecord) bool { return r.Thread != nil })
	if want := workerToolPATH(mergePATH(login, daemonPath)); rec.Env["PATH"] != want {
		t.Fatalf("PATH = %q, want %q", rec.Env["PATH"], want)
	}
}

func TestRoleOpenCodeServerUsesLoginShellPATH(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	login := t.TempDir()
	n, _ := startCodexCTONode(t, func(c *Config) {
		c.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return login }}
	})
	daemonPath := os.Getenv("PATH")
	s, _ := opsOpenCodeServer(n.d)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()
	if err := n.d.startRoleOpenCode(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer n.d.stopRoleOpenCode(s, "test")
	var rec fakeOCRecord
	eventually(t, "the fake opencode record", func() bool {
		raw, err := os.ReadFile(filepath.Join(s.Spec().Folder(), "fake-opencode.json"))
		return err == nil && json.Unmarshal(raw, &rec) == nil
	})
	if want := workerToolPATH(mergePATH(login, daemonPath)); rec.Env["PATH"] != want {
		t.Fatalf("PATH = %q, want %q", rec.Env["PATH"], want)
	}
}

// The engine starts, keeps, reaps after a crash and stops a role's private
// Codex app server from the role's data alone. The thread is resumed after a
// crash. A role that is not the CTO never touches the CTO's record, so its
// process tree is not a CTO peer.
func TestRoleSessionCodexServerLifecycle(t *testing.T) {
	n, logs := startCodexCTONode(t)
	s, stored := opsCodexServer(n.d)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()

	// Start.
	rpc, thread, fresh, err := n.d.startRoleCodex(ctx, s, "gpt-fake", true)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh || thread == "" || *stored != thread {
		t.Fatalf("start: fresh %v thread %q stored %q", fresh, thread, *stored)
	}
	pid := s.State.pid.Load()
	rec := readCodex(t, s.Dir, func(r fakeCodexRecord) bool { return r.Thread != nil })
	if rec.Pid != int(pid) || rec.Cwd != s.Dir || rec.Thread["developerInstructions"] != "You run ops." || rec.Thread["cwd"] != s.Dir {
		t.Fatalf("server pid %d (want %d), cwd %q, thread %v", rec.Pid, pid, rec.Cwd, rec.Thread)
	}
	if strings.Contains(strings.Join(rec.Args, " "), ctoCodexMCP) {
		t.Fatalf("the ops server carries the CTO's MCP server: %q", rec.Args)
	}
	if n.d.isCTOPeer(int(pid)) || (rec.ChildPid > 1 && n.d.isCTOPeer(rec.ChildPid)) || n.d.codexCTO.pid.Load() != 0 {
		t.Fatal("another role's Codex server counts as the CTO")
	}

	// Keep: a running server and its thread are left alone.
	again, againThread, againFresh, err := n.d.startRoleCodex(ctx, s, "gpt-fake", true)
	if err != nil || again != rpc || againThread != thread || againFresh || s.State.pid.Load() != pid {
		t.Fatalf("keep: same rpc %v thread %q fresh %v err %v", again == rpc, againThread, againFresh, err)
	}

	// Crash: the engine reaps the dead server, starts another and resumes the
	// stored thread in it.
	killRoleServer(t, s.Mu, pid, s.State.runningLocked)
	_, resumed, resumedFresh, err := n.d.startRoleCodex(ctx, s, "gpt-fake", true)
	if err != nil {
		t.Fatal(err)
	}
	if resumed != thread || resumedFresh || s.State.pid.Load() == pid || s.State.pid.Load() == 0 {
		t.Fatalf("after a crash: thread %q (want %q), fresh %v, pid %d (old %d)", resumed, thread, resumedFresh, s.State.pid.Load(), pid)
	}
	if rec := readCodex(t, s.Dir, func(r fakeCodexRecord) bool { return r.Resumed > 0 }); rec.ResumeParams["threadId"] != thread {
		t.Fatalf("resume params %v", rec.ResumeParams)
	}

	// Stop.
	pid = s.State.pid.Load()
	n.d.stopRoleCodex(s, "requested")
	s.Mu.Lock()
	bound := s.State.cmd != nil || s.State.rpc != nil || s.State.thread != "" || s.State.pid.Load() != 0
	s.Mu.Unlock()
	if bound {
		t.Fatal("stopped server is still bound")
	}
	if err := syscall.Kill(int(pid), 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("stopped server process is alive: %v", err)
	}
	if !strings.Contains(logs.String(), "ops.stop harness=codex reason=requested") {
		t.Fatalf("no stop line in the log:\n%s", logs.String())
	}
}

// The engine starts, keeps, reaps after a crash and stops a role's private
// OpenCode server from the role's data alone. The server's configuration is
// the role's own agent, and it is never a CTO peer.
func TestRoleSessionOpenCodeServerLifecycle(t *testing.T) {
	n, logs := startCodexCTONode(t)
	s, cleared := opsOpenCodeServer(n.d)
	dir := s.Spec().Folder()
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()

	// Start.
	if err := n.d.startRoleOpenCode(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.Mu.Lock()
	pid, gen, base, identity := s.State.pid.Load(), s.State.gen, s.State.base, s.State.identity
	s.Mu.Unlock()
	if pid <= 1 || base == "" || !strings.HasPrefix(identity, "ops:") {
		t.Fatalf("started server: pid %d base %q identity %q", pid, base, identity)
	}
	var rec fakeOCRecord
	eventually(t, "the fake opencode record", func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "fake-opencode.json"))
		return err == nil && json.Unmarshal(raw, &rec) == nil && rec.Pid == int(pid)
	})
	if rec.Cwd != dir || rec.Env["XDG_DATA_HOME"] != filepath.Join(dir, "data") || rec.Env["AGENT_NET_CTO"] != "" {
		t.Fatalf("server cwd %q env %v", rec.Cwd, rec.Env)
	}
	var cfg struct {
		Agents map[string]struct {
			System      string          `json:"system"`
			Permissions []ctoPermission `json:"permissions"`
		} `json:"agents"`
		MCP any `json:"mcp"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "opencode.json"))
	if err != nil || json.Unmarshal(raw, &cfg) != nil {
		t.Fatalf("opencode.json: %v %s", err, raw)
	}
	if ops := cfg.Agents["ops"]; len(cfg.Agents) != 1 || ops.System != "You run ops." || !reflect.DeepEqual(ops.Permissions, openCodeUnattendedPermissions()) || cfg.MCP != nil {
		t.Fatalf("ops server config: %s", raw)
	}
	if n.d.isCTOPeer(int(pid)) || (rec.ChildPid > 1 && n.d.isCTOPeer(rec.ChildPid)) || n.d.cto.pid.Load() != 0 {
		t.Fatal("another role's OpenCode server counts as the CTO")
	}

	// Keep: a running server is left alone.
	if err := n.d.startRoleOpenCode(ctx, s); err != nil || s.State.pid.Load() != pid {
		t.Fatalf("keep: pid %d (want %d) err %v", s.State.pid.Load(), pid, err)
	}

	// Crash: the engine forgets the dead server and starts another.
	killRoleServer(t, s.Mu, pid, s.State.runningLocked)
	if err := n.d.startRoleOpenCode(ctx, s); err != nil {
		t.Fatal(err)
	}
	if next := s.State.pid.Load(); next == pid || next == 0 || *cleared != 1 {
		t.Fatalf("after a crash: pid %d (old %d), cleared %d", next, pid, *cleared)
	}
	if !strings.Contains(logs.String(), "ops.crash harness=opencode") {
		t.Fatalf("no crash line in the log:\n%s", logs.String())
	}

	// Stop.
	pid = s.State.pid.Load()
	n.d.stopRoleOpenCode(s, "requested")
	s.Mu.Lock()
	bound, moved := s.State.cmd != nil || s.State.base != "" || s.State.pid.Load() != 0, s.State.gen > gen+1
	s.Mu.Unlock()
	if bound || !moved || *cleared != 2 {
		t.Fatalf("stop: bound %v, generation moved %v, cleared %d", bound, moved, *cleared)
	}
	if err := syscall.Kill(int(pid), 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("stopped server process is alive: %v", err)
	}
	if !strings.Contains(logs.String(), "ops.stop harness=opencode reason=requested") {
		t.Fatalf("no stop line in the log:\n%s", logs.String())
	}
}

// Only the local daemon's role engine may launch a role's private Codex or
// OpenCode server: the launch carries the role's MCP profile, full power and
// prompt.
func TestRoleSessionPrivateServerLaunchIsLocalOnly(t *testing.T) {
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}}
	codex, _ := opsCodexServer(d)
	if _, err := d.launchLocalRoleCodex(context.Background(), codex); err == nil || !strings.Contains(err.Error(), "reserved for local daemon role launches") {
		t.Fatalf("Codex launch outside the role engine: %v", err)
	}
	if _, err := os.Stat(codex.Dir); !os.IsNotExist(err) {
		t.Fatalf("refused Codex launch made the folder: %v", err)
	}
	openCode, _ := opsOpenCodeServer(d)
	if _, err := d.launchLocalRoleOpenCode(context.Background(), openCode, 0); err == nil || !strings.Contains(err.Error(), "reserved for local daemon role launches") {
		t.Fatalf("OpenCode launch outside the role engine: %v", err)
	}
	if _, err := os.Stat(openCode.Spec().Folder()); !os.IsNotExist(err) {
		t.Fatalf("refused OpenCode launch made the folder: %v", err)
	}
}

// The CTO's private Codex and OpenCode servers are the CTO's roleSpec on the
// shared engine: their records are the ones isCTOPeer reads, under cto.mu, in
// the CTO's own folders.
func TestCTOPrivateServersAreTheCTORoleSpec(t *testing.T) {
	ctx := context.Background()
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}}
	codex := d.ctoCodexServer()
	if codex.Dir != filepath.Join(d.cfg.StateDir, "cto", "codex") || codex.State != &d.codexCTO || codex.Mu != &d.cto.mu || codex.LogPrefix != "cto" {
		t.Fatalf("CTO Codex server: %+v", codex)
	}
	if got, want := codex.Spec(ctx), d.ctoRoleSpec(ctx); got.Name != want.Name || got.MCPProfile != toolcatalog.RoleCTO || !got.FullPower || !got.AutoMemoryOff || got.InitialPrompt != want.InitialPrompt {
		t.Fatalf("CTO Codex spec %+v, want %+v", got, want)
	}
	openCode := d.ctoOpenCodeServer()
	if openCode.State != &d.cto.openCodeRoleRuntime || openCode.Mu != &d.cto.mu || openCode.LogPrefix != "cto" || openCode.Ready == nil {
		t.Fatalf("CTO OpenCode server: %+v", openCode)
	}
	spec, want := openCode.Spec(), d.ctoOpenCodeRoleSpec()
	if spec.Name != want.Name || spec.MCPProfile != toolcatalog.RoleCTO || !spec.FullPower || spec.InitialPrompt != ctoBrief || spec.Folder() != filepath.Join(d.cfg.StateDir, "cto") {
		t.Fatalf("CTO OpenCode spec %+v", spec)
	}
}

// The role engine moves a role onto the harness its pick names: it keeps a
// pick on the same harness and clears the stored conversation when the pick
// names another harness or asks for a new one, so the role starts fresh.
func TestRoleSessionHarnessPick(t *testing.T) {
	cases := []struct {
		name string
		pick protocol.RolePickResult
		want []string
	}{
		{"keep", protocol.RolePickResult{Harness: "codex", Model: "m"}, nil},
		{"fallback to another harness", protocol.RolePickResult{Harness: "claude", Model: "opus"}, []string{"clear claude"}},
		{"fallback with a new conversation", protocol.RolePickResult{Harness: "opencode", NewConversation: true}, []string{"clear opencode"}},
		{"new conversation on the same harness", protocol.RolePickResult{Harness: "codex", NewConversation: true}, []string{"clear codex"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Daemon{}
			var steps []string
			got, err := d.pickRoleHarness(context.Background(), roleHarnessMove{
				Current: "codex",
				Pick:    func(context.Context) (protocol.RolePickResult, error) { return tc.pick, nil },
				Clear: func(h string) error {
					steps = append(steps, "clear "+h)
					return nil
				},
			})
			if err != nil || got != tc.pick || !reflect.DeepEqual(steps, tc.want) {
				t.Fatalf("pick %+v err %v steps %q, want %q", got, err, steps, tc.want)
			}
		})
	}
}
