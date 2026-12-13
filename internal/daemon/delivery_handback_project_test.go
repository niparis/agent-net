package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/repoinfo"
)

// workerNamedWorktree makes a repository demo with the worker's worktree on
// branch feat/x, in the folder shape the daemon uses on the real machine:
// <state>/daemon/worktrees/w_<id>. A failed repo read must not name the worker
// folder as the project.
func workerNamedWorktree(t *testing.T) (repo, wt string) {
	t.Helper()
	repo = newRepo(t, "demo")
	wt = t.TempDir() + "/worktrees/w_handback"
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feat/x", wt)
	writeFiles(t, wt, map[string]string{"a.txt": "a\n"})
	gitIn(t, wt, "add", "a.txt")
	gitIn(t, wt, "commit", "-q", "-m", "feat")
	return repo, wt
}

// handbackWorker is the worker that handed back in workerNamedWorktree.
func handbackWorker(t *testing.T, repo, wt, project string) *worker {
	t.Helper()
	return &worker{id: "w_handback", worktree: wt, branch: "feat/x", base: gitHead(t, repo, "main"),
		owner: "s_owner", sessionID: "s_worker", project: project, title: "Add a", difficultyUsed: "normal"}
}

// On 2026-12-14 a worker's complete hand-back filed its change under
// "w_f09affaa528857c7", the worker id, instead of agent-net. Its worktree lives
// at <state>/daemon/worktrees/w_<id>, and the hand-back let a repo read of that
// folder replace the project the worker was started for. A failed read used to
// fall back to the folder name, so the change landed in a project no step owner
// knew. A failed read now gives no project, and the hand-back records the
// worker's own project.
func TestHandbackRecordsTheWorkersStartProject(t *testing.T) {
	repo, wt := workerNamedWorktree(t)
	w := handbackWorker(t, repo, wt, "shop")
	d, f := handbackRecordDaemon(t)
	// git cannot answer this read, as when its process is killed under load.
	d.repo = repoinfo.New()
	d.repo.Timeout = time.Nanosecond
	if got := d.repo.Lookup(wt).Project; got != "" {
		t.Fatalf("a failed repo read named the project %q, want no project", got)
	}

	notice := handBack(t, d, w, handbackDone)

	if q := submitted(t, f); q.Project != "shop" {
		t.Errorf("change.submit project %q, want the worker's project %q", q.Project, "shop")
	}
	if !strings.Contains(notice, "\nchange: ") || strings.Contains(notice, "delivery record:") {
		t.Errorf("the notice does not record the change cleanly:\n%s", notice)
	}
}

// A worker whose start record names no project has nothing to file under. The
// hand-back says so in the notice and records no change, rather than guessing a
// project from the folder it ran in.
func TestHandbackWithoutAWorkerProjectReportsAProblem(t *testing.T) {
	repo, wt := workerNamedWorktree(t)
	w := handbackWorker(t, repo, wt, "")
	d, f := handbackRecordDaemon(t)
	d.repo = repoinfo.New()

	notice := handBack(t, d, w, handbackDone)

	if frames := f.frames(protocol.FrameChangeSubmit); len(frames) != 0 {
		t.Errorf("the hand-back filed a change under a guessed project: %s", frames)
	}
	if !strings.Contains(notice, "\ndelivery record: ") || !strings.Contains(notice, "names no project") {
		t.Errorf("the notice does not report the missing project:\n%s", notice)
	}
}
