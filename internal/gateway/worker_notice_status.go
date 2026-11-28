package gateway

import (
	"strings"
)

// workerNoticeStatus keeps the completion status separate from the push
// warning on the same line. Older notices contain the status alone.
func workerNoticeStatus(body string) (string, bool) {
	const prefix = "[agent-net worker notice]\nstatus: "
	if !strings.HasPrefix(body, prefix) {
		return "", false
	}
	status, _, _ := strings.Cut(strings.TrimPrefix(body, prefix), "\n")
	status = strings.TrimSuffix(status, ", NOT PUSHED: uncommitted changes in the worktree")
	return status, true
}
