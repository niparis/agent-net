package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/toolcatalog"
)

// opsClaudeJob is a role that is not the CTO, kept as a private Claude job on
// the shared engine. Its record and lock are its own.
func opsClaudeJob(d *Daemon) (claudeRoleJob, *sync.Mutex) {
	mu := &sync.Mutex{}
	return claudeRoleJob{
		Name:          "agent-net-ops",
		Dir:           filepath.Join(d.cfg.StateDir, "ops", "claude"),
		Label:         "ops Claude",
		LogPrefix:     "ops",
		RestartNotice: "ops restarted",
		Spec: func(context.Context) roleSpec {
			return roleSpec{Name: "ops", MCPProfile: toolcatalog.RoleAgent, AutoMemoryOff: true, InitialPrompt: "You run ops."}
		},
		State: &claudeRoleRuntime{},
		Mu:    mu,
	}, mu
}

// The engine starts, keeps, adopts, resumes with the recoverable fallback and
// stops a role's private Claude job from the role's data alone. A role that is
// not the CTO never touches the CTO's record, so its process tree is not a CTO
// peer.
func TestRoleSessionClaudeJobLifecycle(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	j, mu := opsClaudeJob(n.d)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	bound := func() (string, string, *claudeRoleRoot) {
		mu.Lock()
		defer mu.Unlock()
		return j.State.ref, j.State.sessionID(), j.State.root.Load()
	}

	// Start.
	if err := n.d.startRoleClaude(ctx, j, "", "opus", ""); err != nil {
		t.Fatal(err)
	}
	ref, session, root := bound()
	if ref == "" || session == "" || root == nil {
		t.Fatalf("started job not bound: ref %q session %q root %v", ref, session, root)
	}
	rec := readClaude(t, j.Dir)
	if argValue(rec.Args, "--name") != j.Name || argValue(rec.Args, "--model") != "opus" || argValue(rec.Args, "--append-system-prompt") != "You run ops." {
		t.Fatalf("launch args: %v", rec.Args)
	}
	if n.d.isCTOPeer(root.pid) || n.d.IsClaudeCTOJob(ref) {
		t.Fatal("another role's job counts as the CTO")
	}

	// Keep: the same conversation and model leave the running job alone.
	if err := n.d.startRoleClaude(ctx, j, session, "opus", ""); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := bound(); again != ref {
		t.Fatalf("kept job changed: %q -> %q", ref, again)
	}

	// Adopt: a daemon restart forgets the record; the live job is bound again.
	mu.Lock()
	j.releaseLocked()
	mu.Unlock()
	if !n.d.adoptRoleClaude(j, func() (string, bool) { return "opus", true }) {
		t.Fatal("live job was not adopted")
	}
	if again, _, _ := bound(); again != ref {
		t.Fatalf("adopted job %q, want %q", again, ref)
	}

	// Stop.
	n.d.stopRoleClaude(j, "requested")
	if again, _, root := bound(); again != "" || root != nil {
		t.Fatalf("stopped job still bound: %q %v", again, root)
	}

	// Resume that Claude Code refuses: the engine starts a new conversation
	// and records the restart.
	t.Setenv("FAKE_CLAUDE_RESUME_FAILURE", "missing")
	if err := n.d.startRoleClaude(ctx, j, session, "opus", ""); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	restarted := j.State.restarted
	mu.Unlock()
	if _, fresh, _ := bound(); !restarted || fresh == "" || fresh == session || fresh == "failed-copy" {
		t.Fatalf("fallback: restarted %v session %q (old %q)", restarted, fresh, session)
	}
	if got := argValue(readClaude(t, j.Dir).Args, "--resume"); got != "" {
		t.Fatalf("fallback resumed %q", got)
	}
	n.d.stopRoleClaude(j, "requested")
}

// Only the local daemon's role engine may launch a role's private Claude job:
// its launch carries the role's MCP profile, full power and prompt.
func TestRoleSessionClaudeJobLaunchIsLocalOnly(t *testing.T) {
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}}
	j, _ := opsClaudeJob(d)
	_, err := d.launchLocalRoleClaude(context.Background(), j, "", "opus", "")
	if err == nil || !strings.Contains(err.Error(), "reserved for local daemon role launches") {
		t.Fatalf("launch outside the role engine: %v", err)
	}
	if _, statErr := os.Stat(j.Dir); !os.IsNotExist(statErr) {
		t.Fatalf("refused launch made the folder: %v", statErr)
	}
}

// The CTO's Claude job is the CTO's roleSpec on the shared engine: its record
// is the one isCTOPeer reads, under cto.mu, in its private folder.
func TestCTOClaudeJobIsTheCTORoleSpec(t *testing.T) {
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}}
	j := d.ctoClaudeJob()
	if j.Name != ctoClaudeJobName || j.Dir != filepath.Join(d.cfg.StateDir, "cto", "claude") || j.State != &d.claudeCTO || j.Mu != &d.cto.mu || j.Skills != (skillNode{Agent: "cto"}) || j.RestartNotice != claudeCTORestartNotice {
		t.Fatalf("CTO Claude job: %+v", j)
	}
	spec := j.Spec(context.Background())
	if spec.Name != "cto" || spec.MCPProfile != toolcatalog.RoleCTO || !spec.FullPower || !spec.AutoMemoryOff || !strings.HasPrefix(spec.InitialPrompt, ctoBrief) {
		t.Fatalf("CTO Claude job spec: %+v", spec)
	}
}
