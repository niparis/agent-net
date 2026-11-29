package protocol

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

func TestClaudeWorkerBriefDoesNotInstructGitPush(t *testing.T) {
	body := WorkerTaskBodyBriefBar("claude", WorkerBrief{Notes: "do work"}, "/tmp/worktree", "agent-net/w_test", "", "", "", WorkersSandboxed, "", settings.Snapshot{}, "", nil)
	if strings.Contains(body, "git push") {
		t.Errorf("the Claude worker brief contains 'git push':\n%s", body)
	}
	want := "Commit your work with `git add` and `git commit` as separate commands (not chained with other commands); do not push; agent-net pushes the branch on hand-back when it is needed."
	if !strings.Contains(body, want) {
		t.Errorf("the Claude worker brief lacks %q:\n%s", want, body)
	}
}
