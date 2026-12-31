package daemon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// commitTestDaemon is a daemon with private state, enough for the worktree and
// commit hook helpers. It never touches the real setup.
func commitTestDaemon(t *testing.T) *Daemon {
	t.Helper()
	stateDir := t.TempDir()
	// The temp folder is set, so a test never makes the real one under /tmp or /dev/shm.
	return &Daemon{cfg: Config{StateDir: stateDir, WorkerTmp: filepath.Join(stateDir, "tmp")}, log: log.New(io.Discard, "", 0)}
}

// commitTestWorker makes a worktree for a worker with a full identity.
func commitTestWorker(t *testing.T, d *Daemon) (*worker, string) {
	t.Helper()
	repo := newRepo(t, "commit-project")
	w := &worker{
		id: protocol.NewID("w"), harness: "codex", project: "commit-project",
		path: repo, model: "gpt-6.1-terra:high", owner: protocol.NewID("s"), ownerName: "agent-net",
		difficultyAsked: "normal", sessionID: protocol.NewID("s"),
	}
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	return w, w.worktree
}

// gitTestEnv is a git environment without the owner's global or system config.
// extra comes last, so it wins over an inherited value.
func gitTestEnv(extra map[string]string) []string {
	var clean []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "GIT_CONFIG_COUNT" || strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") || strings.HasPrefix(key, "AGENT_NET_TRAILER_") {
			continue
		}
		clean = append(clean, entry)
	}
	env := append(clean,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// gitWithEnv returns stdout only. Git can print warnings on stderr (on macOS,
// xcrun does when its cache folder is refused), and they must not become
// part of a value the test compares.
func gitWithEnv(t *testing.T, dir string, extra map[string]string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitTestEnv(extra)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// fakeHarnessCommit is a stand-in for a worker harness: it commits what it
// changed in the worktree, with the environment the daemon gave it.
func fakeHarnessCommit(t *testing.T, dir string, env map[string]string, message string) {
	t.Helper()
	if err := runFakeHarnessCommit(dir, env, message); err != nil {
		t.Fatalf("fake harness: %v", err)
	}
}

func runFakeHarnessCommit(dir string, env map[string]string, message string) error {
	script := "set -e\ngit add -A\ngit commit -q -m " + testShellQuote(message) + "\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	cmd.Env = gitTestEnv(env)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

func testShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func trailerValue(t *testing.T, dir, key string) string {
	t.Helper()
	return gitWithEnv(t, dir, nil, "log", "-1", "--format=%(trailers:key="+key+",valueonly)")
}

func wantTrailers(w *worker) map[string]string {
	return map[string]string{
		"Agent-Net-Worker":     w.sessionID,
		"Agent-Net-Model":      "gpt-6.1-terra:high",
		"Agent-Net-Harness":    "codex",
		"Agent-Net-Difficulty": "normal",
		"Agent-Net-Caller":     "agent-net (" + w.owner + ")",
	}
}

func TestWorkerCommitHasIdentityTrailers(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	env := d.workerCommitEnv(w)
	if env == nil {
		t.Fatal("the worker has no commit environment")
	}
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, env, "work from the harness")

	for key, want := range wantTrailers(w) {
		if got := trailerValue(t, dir, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestWorkerCommitRunsProjectHook(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	hooks := filepath.Join(w.mainPath, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	projectHook := filepath.Join(hooks, "prepare-commit-msg")
	if err := os.WriteFile(projectHook, []byte("#!/bin/sh\necho 'Project-Hook-Ran: yes' >> \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := d.workerCommitEnv(w)
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, env, "work with a project hook")

	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "Project-Hook-Ran: yes") {
		t.Errorf("the project's prepare-commit-msg hook did not run:\n%s", msg)
	}
	for key, want := range wantTrailers(w) {
		if got := trailerValue(t, dir, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestWorkerWithoutWorktreeHasNoCommitHook(t *testing.T) {
	d := commitTestDaemon(t)
	w := &worker{id: protocol.NewID("w"), harness: "codex", sessionID: protocol.NewID("s")}
	pairs := gitConfigPairs(d.workerCommitEnv(w))
	if _, ok := pairs["core.hooksPath"]; ok {
		t.Fatalf("a worker without a worktree got the commit hook folder: %v", pairs)
	}
	if _, ok := pairs["core.excludesFile"]; ok {
		t.Fatalf("a worker without a worktree got an excludes file: %v", pairs)
	}
}

// A worker without a worktree commits in the owner's checkout. It still must
// not run gc or maintenance: a repack from inside its sandbox is denied on the
// shared .git and would repack the owner's repository when it is allowed.
func TestWorkerWithoutWorktreeRunsNoAutoGc(t *testing.T) {
	d := commitTestDaemon(t)
	w := &worker{id: protocol.NewID("w"), harness: "codex", sessionID: protocol.NewID("s")}
	pairs := gitConfigPairs(d.workerCommitEnv(w))
	if pairs["gc.auto"] != "0" || pairs["maintenance.auto"] != "false" {
		t.Fatalf("git config of a worker without a worktree = %v, want gc.auto=0 and maintenance.auto=false", pairs)
	}
}

// gitConfigPairs reads the command-scope git config (GIT_CONFIG_COUNT and
// GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n) of an environment map.
func gitConfigPairs(env map[string]string) map[string]string {
	pairs := map[string]string{}
	n, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	for i := 0; i < n; i++ {
		pairs[env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]] = env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)]
	}
	return pairs
}

func TestWorkerCommitPreCommitHookCanBlock(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	hooks := filepath.Join(w.mainPath, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := d.workerCommitEnv(w)
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runFakeHarnessCommit(dir, env, "this commit must be blocked"); err == nil {
		t.Fatal("the project's pre-commit hook did not block the worker's commit")
	}
	if n := gitWithEnv(t, dir, nil, "rev-list", "--count", "HEAD"); n != "1" {
		t.Fatalf("the blocked commit was made: %s commits", n)
	}
}

func TestWorkerCommitMsgHookRuns(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	hooks := filepath.Join(w.mainPath, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\necho 'Commit-Msg-Ran: yes' >> \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := d.workerCommitEnv(w)
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, env, "work with a commit-msg hook")
	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "Commit-Msg-Ran: yes") {
		t.Errorf("the project's commit-msg hook did not run:\n%s", msg)
	}
}

func TestCommitOutsideWorkerEnvironmentHasNoTrailers(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	_ = w
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, nil, "a commit outside the worker environment")

	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	if strings.Contains(msg, "Agent-Net-") {
		t.Errorf("a commit outside the worker environment has trailers:\n%s", msg)
	}
}

func TestWorkerCommitUsesSessionLearnedAfterLaunch(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	w.sessionID = ""
	env := d.workerCommitEnv(w) // a sync start knows no session ID yet
	w.sessionID = protocol.NewID("s")
	d.writeWorkerCommitSession(w.id, w.worktree, w.sessionID)
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, env, "work after the session was registered")
	if got := trailerValue(t, dir, "Agent-Net-Worker"); got != w.sessionID {
		t.Errorf("Agent-Net-Worker = %q, want %q", got, w.sessionID)
	}
}

func TestWorkerCommitAmendKeepsOneSet(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	env := d.workerCommitEnv(w)
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, env, "first try")

	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitWithEnv(t, dir, env, "add", "-A")
	gitWithEnv(t, dir, env, "commit", "-q", "--amend", "--no-edit")

	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	for key := range wantTrailers(w) {
		if n := strings.Count(msg, key+":"); n != 1 {
			t.Errorf("%s appears %d times after an amend, want 1:\n%s", key, n, msg)
		}
	}
}

const cursorCoAuthorTrailer = "Co-authored-by: Grok Build <cursoragent@cursor.com>"

// workerCommitTestEnv is the worker git environment with a throwaway HOME, so
// the test never reads the owner's git or Cursor files.
func workerCommitTestEnv(t *testing.T, d *Daemon, w *worker) map[string]string {
	t.Helper()
	env := d.workerCommitEnv(w)
	if env == nil {
		t.Fatal("the worker has no commit environment")
	}
	env["HOME"] = t.TempDir()
	return env
}

func commitWorkerChange(t *testing.T, dir string, env map[string]string, body string, args ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitWithEnv(t, dir, env, "add", "-A")
	gitWithEnv(t, dir, env, append([]string{"commit", "-q"}, args...)...)
}

func wantNoCursorCoAuthor(t *testing.T, dir string, w *worker) {
	t.Helper()
	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	if strings.Contains(msg, "cursoragent@cursor.com") {
		t.Errorf("the Cursor co-author trailer stayed:\n%s", msg)
	}
	for key, want := range wantTrailers(w) {
		if got := trailerValue(t, dir, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestWorkerCommitDropsCursorCoAuthorFromTrailer(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	env := workerCommitTestEnv(t, d, w)
	commitWorkerChange(t, dir, env, "from trailer\n", "-m", "work with a Cursor trailer", "--trailer", cursorCoAuthorTrailer)
	wantNoCursorCoAuthor(t, dir, w)
}

func TestWorkerCommitDropsCursorCoAuthorFromMessage(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	env := workerCommitTestEnv(t, d, w)
	commitWorkerChange(t, dir, env, "from message\n", "-m", "work with a Cursor trailer in the message\n\n"+cursorCoAuthorTrailer)
	wantNoCursorCoAuthor(t, dir, w)
}

func TestWorkerCommitAmendDropsCursorCoAuthor(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	env := workerCommitTestEnv(t, d, w)
	commitWorkerChange(t, dir, env, "first\n", "-m", "first try", "--trailer", cursorCoAuthorTrailer)
	commitWorkerChange(t, dir, env, "second\n", "--amend", "--no-edit", "--trailer", cursorCoAuthorTrailer)
	wantNoCursorCoAuthor(t, dir, w)
	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	for key := range wantTrailers(w) {
		if n := strings.Count(msg, key+":"); n != 1 {
			t.Errorf("%s appears %d times after an amend, want 1:\n%s", key, n, msg)
		}
	}
}

func TestWorkerCommitKeepsOtherCoAuthor(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	env := workerCommitTestEnv(t, d, w)
	other := "Co-authored-by: Ada Lovelace <ada@example.com>"
	commitWorkerChange(t, dir, env, "with two co-authors\n", "-m", "work with two co-authors", "--trailer", cursorCoAuthorTrailer, "--trailer", other)
	msg := gitWithEnv(t, dir, nil, "log", "-1", "--format=%B")
	if strings.Contains(msg, "cursoragent@cursor.com") {
		t.Errorf("the Cursor co-author trailer stayed:\n%s", msg)
	}
	if !strings.Contains(msg, other) {
		t.Errorf("a Co-authored-by line with another address was dropped:\n%s", msg)
	}
	for key, want := range wantTrailers(w) {
		if got := trailerValue(t, dir, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestAgyCommitNoWorktreeOrChanges(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	if d.saveWorkerChanges(&worker{harness: "agy"}, "report", "handback", false).SHA != "" {
		t.Fatal("committed without a worktree")
	}
	w, dir := commitTestWorker(t, d)
	w.harness = "agy"
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("work"), 0644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, d.workerCommitEnv(w), "worker commit")
	before := gitOutT(t, dir, "rev-parse", "HEAD")
	if d.saveWorkerChanges(w, "report", "handback", false).SHA != "" {
		t.Fatal("made an extra commit")
	}
	if after := gitOutT(t, dir, "rev-parse", "HEAD"); before != after {
		t.Fatal("HEAD changed")
	}
}

func TestWorkerResumeKeepsBranchWithFixedPrefix(t *testing.T) {
	t.Parallel()
	d := commitTestDaemon(t)
	w, dir := commitTestWorker(t, d)
	oldBranch := w.branch
	if err := os.WriteFile(filepath.Join(dir, "saved.txt"), []byte("saved"), 0644); err != nil {
		t.Fatal(err)
	}
	fakeHarnessCommit(t, dir, d.workerCommitEnv(w), "save work")
	gitWithEnv(t, w.mainPath, nil, "worktree", "remove", dir)
	snap := settings.Snapshot{}
	d.settingsSnapshot.Store(&snap)
	if got := snap.String("delivery.worker_branch_prefix", settings.Where{}); got != "agent-net/" {
		t.Fatalf("the fixed branch prefix is %q", got)
	}
	w.path = w.mainPath
	w.worktree = ""
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if w.branch != oldBranch {
		t.Fatalf("resumed on %q, want %q", w.branch, oldBranch)
	}
	if data, err := os.ReadFile(filepath.Join(w.worktree, "saved.txt")); err != nil || string(data) != "saved" {
		t.Fatalf("lost saved work: %q %v", data, err)
	}
}

func TestWorkerCommitHookPathRequiresStateAndID(t *testing.T) {
	for _, tc := range []struct{ state, id string }{{"", "w_test"}, {t.TempDir(), ""}, {"", ""}} {
		if path, err := workerCommitHookPath(tc.state, tc.id); err == nil || path != "" {
			t.Fatalf("workerCommitHookPath(%q, %q) = %q, %v", tc.state, tc.id, path, err)
		}
	}
	state := t.TempDir()
	if path, err := workerCommitHookPath(state, "w_test"); err != nil || path != filepath.Join(state, "workers", "w_test", "git-hooks") {
		t.Fatalf("valid hook path = %q, %v", path, err)
	}
}
