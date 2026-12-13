package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker gets the skills of its own machine and its repo, as a normal
// session does: its harness reads the home skill folders, and the worktree
// carries the repo's own skills. The daemon asks the gateway for no skill set
// and adds no skill folder to the launch.
func TestWorkerGetsHomeAndRepoSkillsWithoutTheGateway(t *testing.T) {
	home := t.TempDir()
	homeSkill := filepath.Join(home, ".claude", "skills", "home-own")
	if err := os.MkdirAll(homeSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeSkill, "SKILL.md"), []byte("home"), 0o644); err != nil {
		t.Fatal(err)
	}

	g := startGateway(t, t.TempDir(), "")
	var mu sync.Mutex
	var asked []string
	w := startPiNodeWith(t, g, shortSet, func(cfg *Config) {
		cfg.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if strings.HasPrefix(typ, "skills.") || strings.HasPrefix(typ, "node.skill") {
				mu.Lock()
				asked = append(asked, typ)
				mu.Unlock()
			}
			return nil, false, nil
		}
	})
	repo := newRepo(t, "shop")
	repoSkill := filepath.Join(repo, ".claude", "skills", "repo-own")
	if err := os.MkdirAll(repoSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoSkill, "SKILL.md"), []byte("repo"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitWithEnv(t, repo, nil, "config", "core.excludesfile", "/dev/null")
	if err := os.WriteFile(filepath.Join(repo, ".git/info/exclude"), []byte("/.claude/skills/repo-own/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "pi", Model: "openai/gpt-4.1-nano", Task: "say ok", Isolation: protocol.IsolationWorktree})
	if got := argValue(readPi(t, res.Worktree).Args, "--skill"); got != "" {
		t.Fatalf("the launch got a skill folder from the gateway: %s", got)
	}
	if body, err := os.ReadFile(filepath.Join(res.Worktree, ".claude/skills/repo-own/SKILL.md")); err != nil || string(body) != "repo" {
		t.Fatalf("the worktree has no repo skill: %v %q", err, body)
	}
	if _, err := os.Stat(filepath.Join(res.Worktree, ".claude/skills/home-own")); !os.IsNotExist(err) {
		t.Fatal("a home skill was copied into the worktree")
	}
	if _, err := os.Stat(filepath.Join(homeSkill, "SKILL.md")); err != nil {
		t.Fatalf("the home skill is gone: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), asked...)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the daemon asked the gateway for skills: %v", got)
	}
}
