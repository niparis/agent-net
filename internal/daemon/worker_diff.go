package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const handbackDiffMax = 1 << 20

func (d *Daemon) remoteHandbackCaller(ctx context.Context, caller string) bool {
	raw, err := d.call(ctx, "query.agent", protocol.QueryAgent{SessionID: caller})
	if err != nil {
		return false
	}
	var result struct {
		Agent protocol.AgentView `json:"agent"`
	}
	return json.Unmarshal(raw, &result) == nil && result.Agent.NodeID != "" && result.Agent.NodeID != d.cfg.NodeID
}

// prepareRemoteDiff snapshots and scans the patch just like any other sent file.
func (d *Daemon) prepareRemoteDiff(ctx context.Context, w *worker, existing *OutgoingFiles) (*OutgoingFiles, string) {
	if existing != nil {
		if len(existing.Files) >= protocol.MaxFilesPerMessage {
			return nil, "the message already has the maximum number of files"
		}
		for _, f := range existing.Files {
			if f.Entry.Name == "diff.patch" {
				return nil, "a file is already named diff.patch"
			}
		}
	}
	d.wmu.Lock()
	dir, base, branch := w.worktree, w.base, w.branch
	d.wmu.Unlock()
	if dir == "" || !protocol.ValidCommit(base) {
		return nil, "the diff base is unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	head, err := gitOut(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return nil, "the diff head is unavailable"
	}
	if branch != cleanupDefaultBranch(ctx, dir, "") {
		base = handbackDiffBase(ctx, dir, base, head)
	}
	if base == "" {
		return nil, "the diff base is unavailable"
	}
	temp, err := os.MkdirTemp("", "agent-net-diff-")
	if err != nil {
		return nil, "the diff could not be prepared"
	}
	defer os.RemoveAll(temp)
	name := filepath.Join(temp, "diff.patch")
	file, err := os.Create(name)
	if err != nil {
		return nil, "the diff could not be prepared"
	}
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-color", "--no-ext-diff", base, "--")
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		file.Close()
		return nil, "the diff could not be prepared"
	}
	if err = cmd.Start(); err != nil {
		file.Close()
		return nil, "the diff could not be prepared"
	}
	size, copyErr := io.Copy(file, io.LimitReader(stdout, handbackDiffMax+1))
	if size > handbackDiffMax {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	closeErr := file.Close()
	if size > handbackDiffMax {
		return nil, "the diff is too large"
	}
	if copyErr != nil || waitErr != nil || closeErr != nil {
		return nil, "the diff could not be prepared"
	}
	if size == 0 {
		return nil, "the diff is empty"
	}
	out, err := PrepareFiles([]string{name}, FileRules{Roots: []string{temp}, Home: temp}, filepath.Join(d.cfg.StateDir, fileOutgoingFolder))
	if err != nil {
		return nil, "the diff failed the secret scan or could not be prepared"
	}
	if existing != nil {
		out.Files[0].Entry.ID = fmt.Sprintf("f%d", len(existing.Files)+1)
	}
	return out, ""
}
