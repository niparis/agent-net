package daemon

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func stringList(t *testing.T, v any, what string) []string {
	t.Helper()
	if items, ok := v.([]string); ok {
		return items
	}
	items, ok := v.([]any)
	if !ok {
		t.Fatalf("%s is %T, want a list: %v", what, v, v)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("%s holds %T, want strings: %v", what, item, items)
		}
		out = append(out, s)
	}
	return out
}

func hasString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

// A Claude worker's launch carries the write boundary of its permission level
// to the session: its file tools and its Bash sandbox may write only in the
// worker's own worktree, the shared Go caches and the worker's temp folders.
func TestClaudeWorkerLaunchRestrictsWritesToItsWorktree(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)

	res := c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "fake/m1",
		Task: "FAKE:ignore hold the turn", Isolation: protocol.IsolationWorktree})
	rec := readClaude(t, res.Worktree)

	perms, ok := rec.Settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("the launch settings carry no permissions: %v", rec.Settings)
	}
	if perms["blockWritesOutsideWorkingDirectories"] != true {
		t.Errorf("file-tool writes outside the working directory are not refused: %v", perms)
	}
	// Only the worker's temp folder is added to working directories so file
	// tools can write there without opening the cache, git folder or repo.
	addDirs := stringList(t, perms["additionalDirectories"], "permissions.additionalDirectories")
	wantTmp := c.d.namedWorkerTmp()
	if len(addDirs) != 1 || addDirs[0] != wantTmp {
		t.Errorf("permissions.additionalDirectories = %v, want [%s]", addDirs, wantTmp)
	}
	if allow := stringList(t, perms["allow"], "permissions.allow"); !hasString(allow, "WebFetch(domain:*)") {
		t.Errorf("a sandboxed worker's Bash has no host allowed, so its network calls would wait for an answer: %v", allow)
	}

	sandbox, ok := rec.Settings["sandbox"].(map[string]any)
	if !ok {
		t.Fatalf("the launch settings carry no Bash sandbox: %v", rec.Settings)
	}
	if sandbox["enabled"] != true {
		t.Errorf("the Bash sandbox is off: %v", sandbox)
	}
	if sandbox["allowUnsandboxedCommands"] != false {
		t.Errorf("a command could retry outside the sandbox: %v", sandbox)
	}
	files, ok := sandbox["filesystem"].(map[string]any)
	if !ok {
		t.Fatalf("the sandbox carries no filesystem rules: %v", sandbox)
	}
	writes := stringList(t, files["allowWrite"], "sandbox.filesystem.allowWrite")
	for _, want := range []string{res.Worktree, c.d.workerCacheHome(), c.d.namedWorkerTmp()} {
		if !hasString(writes, want) {
			t.Errorf("the worker cannot write %s: %v", want, writes)
		}
	}
	if hasString(writes, "/") || hasString(writes, repo) {
		t.Errorf("the worker may write outside its worktree: %v", writes)
	}
}

// A Claude worker's Bash sandbox keeps one rule (decision 0197): it writes its
// worktree, the repository's git folder (so commit, switch -c and worktree add
// work) but not its config and hooks, its cache and temp folders, and
// nothing else; every unix socket and local port stay open.
func TestClaudeWorkerSandboxFollowsTheWriteFence(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)

	res := c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "fake/m1",
		Task: "FAKE:ignore hold the turn", Isolation: protocol.IsolationWorktree})
	rec := readClaude(t, res.Worktree)

	sandbox := rec.Settings["sandbox"].(map[string]any)
	writes := stringList(t, sandbox["filesystem"].(map[string]any)["allowWrite"], "sandbox.filesystem.allowWrite")
	for _, want := range []string{res.Worktree, filepath.Join(repo, ".git"), c.d.workerCacheHome(), c.d.namedWorkerTmp()} {
		if !hasString(writes, want) {
			t.Errorf("the worker cannot write %s: %v", want, writes)
		}
	}
	for _, p := range writes {
		if p == "/" || p == repo || p == os.Getenv("HOME") {
			t.Errorf("the worker may write %s, outside the fence: %v", p, writes)
		}
	}
	denied := stringList(t, sandbox["filesystem"].(map[string]any)["denyWrite"], "sandbox.filesystem.denyWrite")
	for _, sub := range []string{"config", "hooks", "info"} {
		if want := filepath.Join(repo, ".git", sub); !hasString(denied, want) {
			t.Errorf("the worker may write %s, whose code git runs outside the sandbox: %v", want, denied)
		}
	}
	network, _ := sandbox["network"].(map[string]any)
	if network["allowAllUnixSockets"] != true || network["allowLocalBinding"] != true {
		t.Errorf("unix sockets or local ports are closed: %v", network)
	}
}

// A Claude worker may run the git commands it needs in its own worktree
// (commit, stage, look at history, switch to a new branch, stash, merge).
// Generic force patterns are gone so harmless -f/--force flags run. Pushing
// stays denied, with or without force and with options before push: the daemon
// pushes a hand-back branch.
func TestClaudeWorkerGitCommandsAllowMergeAndDenyPush(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)

	res := c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "fake/m1",
		Task: "FAKE:ignore hold the turn", Isolation: protocol.IsolationWorktree})
	rec := readClaude(t, res.Worktree)

	perms, ok := rec.Settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("the launch settings carry no permissions: %v", rec.Settings)
	}
	allow := stringList(t, perms["allow"], "permissions.allow")
	for _, want := range []string{
		"Bash(git add:*)", "Bash(git commit:*)", "Bash(git status:*)", "Bash(git diff:*)",
		"Bash(git log:*)", "Bash(git switch:*)", "Bash(git checkout -b:*)", "Bash(git rev-parse:*)",
		"Bash(git show:*)", "Bash(git stash:*)", "Bash(git merge:*)",
	} {
		if !hasString(allow, want) {
			t.Errorf("a Claude worker cannot run %q without a prompt nobody answers: %v", want, allow)
		}
	}
	deny := stringList(t, perms["deny"], "permissions.deny")
	for _, removed := range []string{"Bash(git merge:*)", "Bash(git * --force*)", "Bash(git * -f *)", "Bash(git * -f)"} {
		if hasString(deny, removed) {
			t.Errorf("a Claude worker is still denied %q: %v", removed, deny)
		}
	}
	for _, want := range []string{"Bash(git push:*)", "Bash(git -* push *)", "Bash(git -* push)"} {
		if !hasString(deny, want) {
			t.Errorf("a Claude worker may run %q: %v", want, deny)
		}
	}
	if hasString(allow, "Bash(git push:*)") {
		t.Errorf("a Claude worker is allowed %q: %v", "Bash(git push:*)", allow)
	}

	// Check concrete commands against Claude Code's documented Bash wildcard
	// matching rules.
	mustDeny := []string{
		"git push",
		"git push origin main",
		"git push --force",
		"git push -f origin main",
		"git push --force-with-lease origin feat",
		"git -C /tmp/repo push",
		"git -C /tmp/repo push --force",
		"git -C /tmp/repo push -f origin main",
		"git -c k=v push",
		"git -c k=v push -f",
		"git -c push.default=current push origin main",
		"git --git-dir=/x/.git --work-tree=/x push",
		"git --git-dir=/x/.git push --force origin main",
		"git --no-pager push origin main",
		"git -C /tmp/repo -c k=v push --force",
	}
	for _, cmd := range mustDeny {
		if !anyBashRuleMatches(deny, cmd) {
			t.Errorf("deny rules %v do not block %q", deny, cmd)
		}
	}
	mustNotDeny := []string{
		"git merge --no-edit origin/main",
		"git -C /tmp/repo merge --no-edit origin/main",
		"git rm -q -f file.txt",
		"git checkout -- a && rm -f b",
		`git commit -m "fix push retry bug"`,
		"git grep push",
	}
	for _, cmd := range mustNotDeny {
		if anyBashRuleMatches(deny, cmd) {
			t.Errorf("deny rules %v wrongly block %q", deny, cmd)
		}
	}
	if !anyBashRuleMatches(allow, "git merge --no-edit origin/main") {
		t.Errorf("allow rules %v do not allow git merge", allow)
	}
}

// A Claude worker's launch settings allow only mcp__agent-net__agent_handback
// among MCP and agent-net tools, with no mcp__ wildcard, so Claude Code's auto
// mode check cannot block the worker's final report. Pushing stays denied.
func TestClaudeWorkerAllowsOnlyAgentHandbackMCPTool(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)

	res := c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "fake/m1",
		Task: "FAKE:ignore hold the turn", Isolation: protocol.IsolationWorktree})
	rec := readClaude(t, res.Worktree)

	perms, ok := rec.Settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("the launch settings carry no permissions: %v", rec.Settings)
	}
	allow := stringList(t, perms["allow"], "permissions.allow")
	var mcpOrAgentNet []string
	for _, rule := range allow {
		if strings.HasPrefix(rule, "mcp__") || strings.Contains(rule, "agent-net") || strings.Contains(rule, "agent_handback") || rule == "*" {
			mcpOrAgentNet = append(mcpOrAgentNet, rule)
		}
	}
	const wantRule = "mcp__agent-net__agent_handback"
	if len(mcpOrAgentNet) != 1 || mcpOrAgentNet[0] != wantRule {
		t.Errorf("MCP/agent-net allow rules = %v, want [%s] (all allow rules: %v)", mcpOrAgentNet, wantRule, allow)
	}
	deny := stringList(t, perms["deny"], "permissions.deny")
	for _, want := range []string{"Bash(git push:*)", "Bash(git -* push *)", "Bash(git -* push)"} {
		if !hasString(deny, want) {
			t.Errorf("a Claude worker may run %q: %v", want, deny)
		}
	}
	for _, rule := range deny {
		if rule == wantRule || strings.HasPrefix(rule, "mcp__") {
			t.Errorf("deny rules block MCP tool %q: %v", rule, deny)
		}
	}
}

// claudeBashRuleMatches implements Claude Code's documented Bash(...) wildcard
// semantics: `:*` at the end equals ` *`; a trailing ` *` also matches the bare
// command only when it is the rule's only wildcard.
func claudeBashRuleMatches(rule, cmd string) bool {
	if !strings.HasPrefix(rule, "Bash(") || !strings.HasSuffix(rule, ")") {
		return false
	}
	pat := rule[len("Bash(") : len(rule)-1]
	if strings.HasSuffix(pat, ":*") {
		pat = pat[:len(pat)-2] + " *"
	}
	var b strings.Builder
	b.WriteByte('^')
	if strings.Count(pat, "*") == 1 && strings.HasSuffix(pat, " *") {
		b.WriteString(regexp.QuoteMeta(pat[:len(pat)-2]))
		b.WriteString("(?: .*)?")
	} else {
		parts := strings.Split(pat, "*")
		for i, p := range parts {
			if i > 0 {
				b.WriteString(".*")
			}
			b.WriteString(regexp.QuoteMeta(p))
		}
	}
	b.WriteByte('$')
	re := regexp.MustCompile(b.String())
	return re.MatchString(cmd)
}

func anyBashRuleMatches(rules []string, cmd string) bool {
	for _, part := range strings.Split(cmd, "&&") {
		sub := strings.TrimSpace(part)
		for _, rule := range rules {
			if claudeBashRuleMatches(rule, sub) {
				return true
			}
		}
	}
	return false
}
