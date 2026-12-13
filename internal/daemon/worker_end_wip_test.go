package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerEndWIP(t *testing.T) {
	repo := initWIPRepo(t)
	branch := gitOutT(t, repo, "branch", "--show-current")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored.txt"), []byte("ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "large.bin"), make([]byte, 5_000_001), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "binary.dat"), []byte{0, 1, 2, 3}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Make the ignore rule part of the baseline so only worker changes are tested.
	gitRunT(t, repo, "add", ".gitignore")
	gitRunT(t, repo, "commit", "-m", "ignore rule")
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: repo, branch: branch}
	got := d.saveWorkerEndWIP(w, "stopped")
	if got.Failed != "" {
		t.Fatal(got.Failed)
	}
	if got.SHA == "" || got.Files != 2 || !strings.Contains(got.Skipped, "large.bin") || !strings.Contains(got.Skipped, "binary.dat") || !strings.Contains(got.noticeDetail(), "left uncommitted changes; committed as WIP ") || !strings.Contains(got.noticeDetail(), ": 2 files") {
		t.Fatalf("unexpected commit result: %+v", got)
	}
	if gitOutT(t, repo, "show", "-s", "--format=%an <%ae>") != "agent-net <agent-net@localhost>" {
		t.Fatal("wrong WIP author")
	}
	if msg := gitOutT(t, repo, "show", "-s", "--format=%B"); !strings.HasPrefix(msg, "WIP: uncommitted changes at worker end (stopped)\n") || !strings.Contains(msg, "Agent-Net-Difficulty: normal") {
		t.Fatalf("wrong WIP message:\n%s", msg)
	}
	if strings.Contains(gitOutT(t, repo, "show", "--format=", "--name-only", "HEAD"), "ignored.txt") {
		t.Fatal("ignored file committed")
	}
}

// The notice counts the committed files, and "1 file" must not read "1 files".
func TestWorkerEndCommitNoticeCountsFilesInSingularAndPlural(t *testing.T) {
	for _, tc := range []struct {
		files int
		want  string
	}{
		{files: 1, want: "left uncommitted changes; committed as WIP abc1234: 1 file"},
		{files: 2, want: "left uncommitted changes; committed as WIP abc1234: 2 files"},
	} {
		got := workerEndCommitResult{SHA: "abc1234", Files: tc.files}.noticeDetail()
		if got != tc.want {
			t.Errorf("noticeDetail() with %d files = %q, want %q", tc.files, got, tc.want)
		}
	}
}

// A tracked file inside a folder that .gitignore matches still appears in git
// status, but git add refuses it. The WIP save leaves it out and commits the
// rest, instead of failing the whole commit.
func TestWorkerEndWIPSkipsTrackedFileInIgnoredFolder(t *testing.T) {
	repo := t.TempDir()
	gitRunT(t, repo, "init", "-b", "main")
	gitRunT(t, repo, "config", "user.name", "Owner")
	gitRunT(t, repo, "config", "user.email", "owner@example.test")
	writeFiles(t, repo, map[string]string{"tracked.txt": "base\n", "data/.gitkeep": "base\n"})
	gitRunT(t, repo, "add", "-A")
	gitRunT(t, repo, "commit", "-q", "-m", "base")
	// The ignore rule comes later, as it does in a repository where the folder
	// is ignored after its placeholder was tracked.
	writeFiles(t, repo, map[string]string{".gitignore": "data\n"})
	gitRunT(t, repo, "add", ".gitignore")
	gitRunT(t, repo, "commit", "-q", "-m", "ignore data")
	wt := filepath.Join(t.TempDir(), "w_1")
	gitRunT(t, repo, "worktree", "add", "-q", "-b", "worker", wt)
	writeFiles(t, wt, map[string]string{"tracked.txt": "work\n", "data/.gitkeep": "work\n"})
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: wt, branch: "worker"}
	got := d.saveWorkerEndWIP(w, "stopped")
	if got.Failed != "" {
		t.Fatalf("the WIP save failed on an ignored leftover: %+v", got)
	}
	if got.SHA == "" || got.Files != 1 {
		t.Fatalf("unexpected commit result: %+v", got)
	}
	if files := gitOutT(t, wt, "show", "--format=", "--name-only", "HEAD"); files != "tracked.txt" {
		t.Fatalf("committed files: %q", files)
	}
	if !strings.Contains(got.Skipped, "data/.gitkeep") {
		t.Fatalf("the ignored leftover is not named: %+v", got)
	}
	if st := gitOutT(t, wt, "status", "--porcelain", "--", "data/.gitkeep"); !strings.Contains(st, "data/.gitkeep") {
		t.Fatalf("the ignored file was staged or changed: %q", st)
	}
}

// A worker that ended without a hand-back still has every leftover saved,
// untracked files included: nobody recorded a head for that work.
func TestWorkerEndWIPWithoutHandbackSavesUntrackedFiles(t *testing.T) {
	repo := initWIPRepo(t)
	writeFiles(t, repo, map[string]string{"sprite.uid": "uid://c0ffee\n"})
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: repo, branch: gitOutT(t, repo, "branch", "--show-current")}
	got := d.saveWorkerEndWIP(w, "lost")
	if got.Failed != "" || got.SHA == "" || got.Files != 1 {
		t.Fatalf("unexpected commit result: %+v", got)
	}
	if files := gitOutT(t, repo, "show", "--format=", "--name-only", "HEAD"); files != "sprite.uid" {
		t.Fatalf("committed files: %q", files)
	}
	if st := gitOutT(t, repo, "status", "--porcelain"); st != "" {
		t.Fatalf("worktree is not clean after the WIP commit: %q", st)
	}
}

// After a complete hand-back, the end of the worker saves tracked edits only.
// Untracked files stay where the worker left them: the branch head is the head
// the change recorded, and a commit of them would move it.
func TestWorkerEndCommitAfterHandbackSavesTrackedOnly(t *testing.T) {
	repo := initWIPRepo(t)
	before := gitOutT(t, repo, "rev-parse", "HEAD")
	writeFiles(t, repo, map[string]string{"tracked.txt": "edited\n", "sprite.uid": "uid://c0ffee\n"})
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: repo, branch: gitOutT(t, repo, "branch", "--show-current"), keepUntracked: true}
	got := d.saveWorkerEndWIP(w, "handback")
	if got.Failed != "" || got.SHA == "" || got.Files != 1 {
		t.Fatalf("unexpected commit result: %+v", got)
	}
	if parent := gitOutT(t, repo, "rev-parse", "HEAD^"); parent != before {
		t.Fatalf("the commit did not sit on the hand-back head: %s", parent)
	}
	if files := gitOutT(t, repo, "show", "--format=", "--name-only", "HEAD"); files != "tracked.txt" {
		t.Fatalf("committed files: %q", files)
	}
	if st := gitOutT(t, repo, "status", "--porcelain", "--", "sprite.uid"); st != "?? sprite.uid" {
		t.Fatalf("the untracked file changed: %q", st)
	}
}

// With no tracked edit and only untracked files, the end of a run that handed
// back makes no commit at all.
func TestWorkerEndCommitAfterHandbackLeavesUntrackedOnlyAlone(t *testing.T) {
	repo := initWIPRepo(t)
	before := gitOutT(t, repo, "rev-parse", "HEAD")
	writeFiles(t, repo, map[string]string{"sprite.uid": "uid://c0ffee\n"})
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: repo, branch: gitOutT(t, repo, "branch", "--show-current"), keepUntracked: true}
	got := d.saveWorkerEndWIP(w, "handback")
	if got.Failed != "" || got.SHA != "" || got.Files != 0 || got.Skipped != "" {
		t.Fatalf("unexpected commit result: %+v", got)
	}
	if after := gitOutT(t, repo, "rev-parse", "HEAD"); after != before {
		t.Fatalf("the branch moved to %s", after)
	}
	if st := gitOutT(t, repo, "status", "--porcelain", "--", "sprite.uid"); st != "?? sprite.uid" {
		t.Fatalf("the untracked file changed: %q", st)
	}
}

func TestWorkerEndWIPEmptyDirDoesNothing(t *testing.T) {
	d := commitTestDaemon(t)
	got := d.saveWorkerEndWIP(&worker{id: "w_end"}, "lost")
	if got.Failed != "" || got.SHA != "" {
		t.Fatalf("a WIP save without a worktree did work: %+v", got)
	}
}

func TestWorkerEndWIPClean(t *testing.T) {
	repo := initWIPRepo(t)
	before := gitOutT(t, repo, "rev-parse", "HEAD")
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: repo, branch: gitOutT(t, repo, "branch", "--show-current")}
	got := d.saveWorkerEndWIP(w, "stopped")
	if got.SHA != "" || got.Files != 0 || got.Failed != "" {
		t.Fatalf("unexpected commit result: %+v", got)
	}
	if gitOutT(t, repo, "rev-parse", "HEAD") != before {
		t.Fatal("clean repo got a commit")
	}
}

// A lock that a running git process holds is never removed: the WIP save
// reports it and leaves the working file alone.
func TestWorkerEndWIPReportsAnIndexLock(t *testing.T) {
	repo := initWIPRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "change.txt"), []byte("change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "index.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	d := commitTestDaemon(t)
	w := &worker{id: "w_end", worktree: repo, branch: gitOutT(t, repo, "branch", "--show-current")}
	got := d.saveWorkerEndWIP(w, "failed")
	if got.Failed == "" {
		t.Fatal("expected staging failure")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "change.txt")); string(got) != "change\n" {
		t.Fatal("working file changed")
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "index.lock")); err != nil {
		t.Fatalf("the index lock was removed: %v", err)
	}
}

func TestWorkerEndCommitResultControlsWorktreeRetention(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  workerEndCommitResult
		keep bool
	}{
		{name: "successful commit", got: workerEndCommitResult{SHA: "abc123", Files: 1}},
		{name: "clean", got: workerEndCommitResult{}},
		{name: "failed", got: workerEndCommitResult{Failed: "git commit failed"}, keep: true},
		{name: "merge in progress", got: workerEndCommitResult{Skipped: "git operation in progress"}, keep: true},
		{name: "excluded files remain", got: workerEndCommitResult{SHA: "abc123", Files: 1, Skipped: "large.bin"}, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.got.keepWorktree(); got != tc.keep {
				t.Errorf("keepWorktree() = %t, want %t", got, tc.keep)
			}
		})
	}
}

func initWIPRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	gitRunT(t, repo, "init", "-b", "worker")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitRunT(t, repo, "add", "tracked.txt")
	gitRunT(t, repo, "commit", "-m", "base")
	return repo
}

func gitRunT(t *testing.T, dir string, args ...string) {
	t.Helper()
	// The machine has no git identity (scripts/test.sh and CI hide it), so the
	// helper sets one. A command with its own -c user.name still wins.
	args = append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.test"}, args...)
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
