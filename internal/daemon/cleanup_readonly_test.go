package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// lockedTree makes a folder like the one a tool leaves under a worker's tmp:
// a directory with no read bit inside a directory with no write bit.
func lockedTree(t *testing.T, dir string) {
	t.Helper()
	sub := filepath.Join(dir, "caddy-data", "caddy")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, sub, "cert", []byte("x"))
	if err := os.Chmod(sub, 0o300); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(sub), 0o500); err != nil {
		t.Fatal(err)
	}
}

// The removal of a worker's private folder must not fail for ever on a
// directory nobody may read: the daemon retried one every ten minutes.
func TestRemoveWorkerFolderWithUnreadableDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "workers", "w_ro")
	lockedTree(t, filepath.Join(dir, "tmp"))
	if err := removeWorkerFolder(dir); err != nil {
		t.Fatalf("removal failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("folder remains: %v", err)
	}
}

// git gives up on a worktree with such a directory, so the merged worker's
// folder would stay for ever.
func TestCleanupRemovesMergedWorktreeWithUnreadableDirectory(t *testing.T) {
	f := newEndedFixture(t)
	dir := f.endWorker("w_ro", "opencode")
	writeFile(t, dir, ".gitignore", []byte("tmp/\n"))
	gitIn(t, dir, "add", ".gitignore")
	gitIn(t, dir, "commit", "-q", "-m", "ignore tmp")
	head := gitHead(t, dir, "HEAD")
	merged := f.pullRequestMerge("agent-net/w_ro", false)
	f.changes["agent-net/w_ro"] = []protocol.ChangeView{endedChange("ch_1", protocol.ChangeMerged, merged, head, time.Now())}
	lockedTree(t, filepath.Join(dir, "tmp"))
	t.Cleanup(func() { _ = removeWorkerFolder(dir) })
	f.clean()
	cleanupGone(t, dir, "agent-net/w_ro", f.repo)
}
