package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// recordTestRun ties a suite that test-run finished to the session that ran it
// and sends it to the gateway. The command line leaves the machine with common
// secrets masked. A run with no known session is not sent: the gateway could
// not tie it to a change.
func (d *Daemon) recordTestRun(ctx context.Context, lc *localConn, rec protocol.TestRun) (protocol.TestRunResult, error) {
	session, _ := d.connSession(lc, rec.Cwd)
	if session == "" {
		return protocol.TestRunResult{Note: "not recorded: no session"}, nil
	}
	if cwd := strings.TrimSpace(rec.Cwd); cwd != "" {
		if head, err := gitOut(ctx, cwd, "rev-parse", "HEAD"); err == nil {
			rec.HeadCommit = strings.TrimSpace(head)
		}
	}
	rec.RunID = protocol.NewID("tr")
	rec.SessionID = session
	rec.Command = testRunText(redact.Secrets(rec.Command), 4000)
	rec.Cwd = testRunText(rec.Cwd, 1000)
	rec.HeadCommit = testRunText(rec.HeadCommit, 100)
	if rec.DurationMS < 0 {
		rec.DurationMS = 0
	}
	if rec.StartedAt <= 0 {
		rec.StartedAt = time.Now().Unix()
	}

	d.mu.Lock()
	l := d.lk
	d.mu.Unlock()
	if l == nil {
		return protocol.TestRunResult{}, errors.New("no gateway link")
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := l.call(callCtx, protocol.FrameNodeTestRun, rec)
	if err != nil {
		return protocol.TestRunResult{}, err
	}
	var result protocol.TestRunResult
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &result); err != nil {
			return protocol.TestRunResult{}, err
		}
	}
	return result, nil
}

// testRunText makes one bounded line of a recorded command or folder. It drops
// control characters so the record cannot add a line to a task.
func testRunText(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	return redact.Cut(s, limit)
}
