package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func workerPushRig(t *testing.T, branch string) (*Daemon, *fakeDeliveryGateway, *worker, string, string) {
	t.Helper()
	w, repo, wt := leftoverWorker(t)
	if branch != "feat/x" {
		gitIn(t, wt, "branch", "-m", branch)
	}
	w.id, w.branch = "w_x", branch
	withOrigin(t, repo)
	gitIn(t, wt, "push", "-q", "origin", branch)
	gitIn(t, wt, "fetch", "-q", "origin")
	d, f := handbackRecordDaemon(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
	})
	return d, f, w, repo, wt
}

func rebaseWorkerBranch(t *testing.T, repo, wt, branch string) string {
	t.Helper()
	name := filepath.Join(repo, "base-change.txt")
	if err := os.WriteFile(name, []byte("base change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "base-change.txt")
	gitIn(t, repo, "commit", "-q", "-m", "advance main")
	gitIn(t, wt, "rebase", "-q", "main")
	return gitHead(t, wt, branch)
}

func gitRemoteHead(t *testing.T, repo, branch string) string {
	t.Helper()
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	return gitOutT(t, repo, "--git-dir="+origin, "rev-parse", "refs/heads/"+branch)
}

func TestHandbackPushRebasedAgentNetBranch(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "agent-net/w_x")
	old := gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x")
	head := rebaseWorkerBranch(t, repo, wt, w.branch)
	if head == old {
		t.Fatal("the rebase did not change the worker head")
	}

	notice := handBack(t, d, w, handbackDone)
	if got := gitRemoteHead(t, repo, "agent-net/w_x"); got != head {
		t.Errorf("origin has %s, want rebased head %s", got, head)
	}
	if strings.Contains(notice, "could not push the branch to origin for the remote step owner") {
		t.Errorf("notice reports a push problem:\n%s", notice)
	}
	if q := submitted(t, f); q.Branch != w.branch || q.HeadCommit != head {
		t.Errorf("submitted branch=%q head=%q, want %s at %s", q.Branch, q.HeadCommit, w.branch, head)
	}
}

func TestHandbackPushLeaseProtectsMovedAgentNetBranch(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "agent-net/w_x")
	tracked := gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x")
	head := rebaseWorkerBranch(t, repo, wt, w.branch)
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	external := filepath.Join(t.TempDir(), "external")
	gitIn(t, repo, "clone", "-q", origin, external)
	gitIn(t, external, "checkout", "-q", "-b", "remote-move", "origin/agent-net/w_x")
	if err := os.WriteFile(filepath.Join(external, "remote-only.txt"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, external, "add", "remote-only.txt")
	gitIn(t, external, "commit", "-q", "-m", "remote move")
	remoteHead := gitHead(t, external, "HEAD")
	gitIn(t, external, "push", "-q", "origin", "HEAD:refs/heads/agent-net/w_x")
	if remoteHead == tracked || gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x") != tracked {
		t.Fatal("the concurrent push did not move origin beyond the daemon's tracked head")
	}

	notice := handBack(t, d, w, handbackDone)
	if got := gitRemoteHead(t, repo, "agent-net/w_x"); got != remoteHead {
		t.Errorf("the concurrent origin head was replaced: got %s, want %s (rebased local head %s)", got, remoteHead, head)
	}
	if !strings.Contains(notice, "could not push the branch to origin for the remote step owner") {
		t.Errorf("notice does not report the rejected push:\n%s", notice)
	}
	if q := submitted(t, f); q.HeadCommit != head {
		t.Errorf("submitted head %s, want local rebased head %s", q.HeadCommit, head)
	}
}

func TestHandbackPushDoesNotForceOtherOrDefaultBranches(t *testing.T) {
	for _, branch := range []string{"release/x", "main"} {
		t.Run(branch, func(t *testing.T) {
			var d *Daemon
			var f *fakeDeliveryGateway
			var w *worker
			var repo, wt string
			if branch == "main" {
				w, repo, wt = leftoverWorker(t)
				wt, w.worktree, w.branch = repo, repo, branch
				w.id = "w_x"
				withOrigin(t, repo)
				gitIn(t, repo, "push", "-q", "origin", "main")
				gitIn(t, repo, "fetch", "-q", "origin")
				d, f = handbackRecordDaemon(t)
				f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
					return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
				})
			} else {
				d, f, w, repo, wt = workerPushRig(t, branch)
			}
			var tracked string
			if branch == "main" {
				if err := os.WriteFile(filepath.Join(wt, "main-change.txt"), []byte("first\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				gitIn(t, wt, "add", "main-change.txt")
				gitIn(t, wt, "commit", "-q", "-m", "main change")
				gitIn(t, wt, "push", "-q", "origin", "main")
				gitIn(t, wt, "fetch", "-q", "origin")
				tracked = gitOutT(t, wt, "rev-parse", "refs/remotes/origin/main")
				gitIn(t, wt, "commit", "--amend", "-q", "-m", "rewritten main change")
			} else {
				tracked = gitOutT(t, wt, "rev-parse", "refs/remotes/origin/"+branch)
				rebaseWorkerBranch(t, repo, wt, branch)
			}
			localHead := gitHead(t, wt, branch)
			if localHead == tracked {
				t.Fatal("setup did not diverge local and remote branch heads")
			}

			notice := handBack(t, d, w, handbackDone)
			if branch == "main" {
				if q := submitted(t, f); q.BaseCommit != w.base {
					t.Errorf("default branch base = %s, want worker start %s", q.BaseCommit, w.base)
				}
			}
			if got := gitRemoteHead(t, repo, branch); got != tracked {
				t.Errorf("origin branch moved to %s, want unchanged %s", got, tracked)
			}
			if !strings.Contains(notice, "could not push the branch to origin for the remote step owner") {
				t.Errorf("notice does not report the rejected push:\n%s", notice)
			}
		})
	}
}
