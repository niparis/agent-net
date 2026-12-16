package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worktree launch answers before its checkout runs, and its task is sent
// afterwards. The report that the start did not begin is kept from the answer
// until the gateway has the task. A daemon that dies in between cannot send it,
// so the next daemon must find it on disk.
func TestWorktreeLaunchHoldsItsNotStartedReportUntilTheTaskIsSent(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	_, owner := helloPi(t, w.node, "owner", repo, true)
	release := holdWorktreeAdd(t)
	ref := protocol.NewID("q")
	if err := g.gw.Store().TrackWorkerStart(ref, w.cfg.NodeID, owner, "shop", "opencode", ""); err != nil {
		t.Fatal(err)
	}

	out, err := w.d.startWorker(context.Background(), protocol.WorkerLaunch{StartRef: ref, Project: "shop", Path: repo, Harness: "opencode", Model: "fake/m1", Owner: owner, Task: "do work", Isolation: protocol.IsolationWorktree})
	if err != nil || !out.Starting {
		t.Fatalf("launch: %+v, %v", out, err)
	}
	if ready, held := heldStartOutcome(t, w, ref); !held || ready {
		t.Fatalf("while the checkout runs: held=%v ready=%v, want held and not ready", held, ready)
	}

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w.waitTask(t, owner, "do work")
	eventually(t, "the held report is dropped once the gateway has the task", func() bool {
		_, held := heldStartOutcome(t, w, ref)
		return !held
	})
}

// heldStartOutcome reports whether a not-started report is kept for a start, and
// whether it is ready to be sent.
func heldStartOutcome(t *testing.T, w *workerNode, ref string) (ready, held bool) {
	t.Helper()
	var n int
	err := w.d.st.db.QueryRow(`SELECT ready FROM start_outcome_outbox WHERE key=?`, notStartedOutcomeKey(ref)).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return n == 1, true
}

// holdWorktreeAdd makes the checkout of a worktree wait until the returned file
// exists, with the real git behind it.
func holdWorktreeAdd(t *testing.T) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(t.TempDir(), "release")
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$3\" = worktree ] && [ \"$4\" = add ]; then i=0; while [ ! -f %q ] && [ \"$i\" -lt 1000 ]; do sleep 0.01; i=$((i + 1)); done; [ -f %q ] || exit 1; fi\nexec %q \"$@\"\n", release, release, git)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return release
}
