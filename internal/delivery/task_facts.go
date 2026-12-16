package delivery

import (
	"context"
	"fmt"
	"strings"
	"time"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	"github.com/niparis/agent-net/internal/protocol"
)

// maxRunsShown keeps a task readable when a revision recorded many suites.
// Every run over the cap is still counted.
const maxRunsShown = 20

// testStepFacts is the fact block a test task shows: the last passing tested
// commit and the runs recorded on it, the suite and runs that failed on the
// previous revision, and the live machine facts the merger cannot see. It
// carries no instruction.
func (s *Store) testStepFacts(c protocol.Change, evidence []protocol.Evidence, session string) string {
	var lines []string
	if pass, ok := lastPassingTest(evidence, c.Revision); ok {
		tested := pass.Fields[protocol.FieldTestedCommit]
		if tested == "" {
			tested = pass.Commit
		}
		line := fmt.Sprintf("last passing test: %s (revision %d", tested, pass.Revision)
		if suite := pass.Fields[protocol.FieldSuite]; suite != "" {
			line += ", suite " + suite
		}
		lines = append(lines, line+")")
		if runs := s.testRuns(c, pass.Revision, false); len(runs) > 0 {
			lines = append(lines, "last passing runs:")
			lines = append(lines, RunLines(runs, true)...)
		}
	}
	if failing := failedLastRevision(evidence, c.Revision); failing != "" {
		lines = append(lines, "failed last revision: "+failing)
		if runs := s.testRuns(c, c.Revision-1, true); len(runs) > 0 {
			lines = append(lines, "failed last revision runs:")
			lines = append(lines, RunLines(runs, false)...)
			for _, command := range s.baseFailures(c, runs) {
				lines = append(lines, "failed on the default branch at "+c.BaseCommit+": "+command)
			}
		}
	}
	if s.deps.MachineFacts != nil {
		if facts := s.deps.MachineFacts(c, session); facts != "" {
			lines = append(lines, facts)
		}
	}
	return strings.Join(lines, "\n")
}

// lastPassingTest is the newest test pass on a revision before the current
// one, before merge.
func lastPassingTest(evidence []protocol.Evidence, revision int) (protocol.Evidence, bool) {
	for i := len(evidence) - 1; i >= 0; i-- {
		e := evidence[i]
		if e.Step == protocol.StepTest && !e.AfterMerge && e.Result == protocol.StepResultPass && e.Revision < revision {
			return e, true
		}
	}
	return protocol.Evidence{}, false
}

// failedLastRevision is the failing suite of the newest test report on the
// revision before the current one. A later pass on that revision means the
// failure was fixed there, so it is not reported.
func failedLastRevision(evidence []protocol.Evidence, revision int) string {
	if revision <= 1 {
		return ""
	}
	for i := len(evidence) - 1; i >= 0; i-- {
		e := evidence[i]
		if e.Step != protocol.StepTest || e.AfterMerge || e.Revision != revision-1 {
			continue
		}
		if e.Result != protocol.StepResultFail {
			return ""
		}
		return e.Fields[protocol.FieldFailingTest]
	}
	return ""
}

// testRuns is the runs a revision recorded, oldest first. failedOnly keeps the
// runs that ended non-zero.
func (s *Store) testRuns(c protocol.Change, revision int, failedOnly bool) []protocol.TestRun {
	if revision < 1 {
		return nil
	}
	failed := int64(0)
	if failedOnly {
		failed = 1
	}
	rows, err := dbdelivery.New(s.db).TestRunsOfRevision(context.Background(), dbdelivery.TestRunsOfRevisionParams{
		ChangeID: c.ID, Revision: int64(revision), FailedOnly: failed,
	})
	if err != nil {
		return nil
	}
	var runs []protocol.TestRun
	for _, row := range rows {
		runs = append(runs, protocol.TestRun{
			Command: row.Command, HeadCommit: row.HeadCommit, ExitCode: int(row.ExitCode), DurationMS: row.DurationMs,
		})
	}
	return runs
}

// baseFailures is the failed commands that a recorded run also failed for on
// the change's base commit. It matches the command line exactly and keeps the
// order the failed runs were shown in.
func (s *Store) baseFailures(c protocol.Change, runs []protocol.TestRun) []string {
	if c.BaseCommit == "" || len(runs) == 0 {
		return nil
	}
	wanted := map[string]bool{}
	for _, r := range runs {
		wanted[r.Command] = true
	}
	commands, err := dbdelivery.New(s.db).FailedTestCommandsAtCommit(context.Background(), dbdelivery.FailedTestCommandsAtCommitParams{
		Project: c.Project, HeadCommit: c.BaseCommit,
	})
	if err != nil {
		return nil
	}
	failed := map[string]bool{}
	for _, command := range commands {
		if wanted[command] {
			failed[command] = true
		}
	}
	var out []string
	for _, r := range runs {
		if failed[r.Command] {
			out = append(out, r.Command)
			delete(failed, r.Command)
		}
	}
	return out
}

// RunLines formats the runs a task shows. The command is cut for the task; the
// stored record keeps the longer line.
func RunLines(runs []protocol.TestRun, withHead bool) []string {
	shown := runs
	var more int
	if len(shown) > maxRunsShown {
		more = len(shown) - maxRunsShown
		shown = shown[more:]
	}
	lines := make([]string, 0, len(shown)+1)
	for _, r := range shown {
		line := "run: " + CleanTestRunText(r.Command, 300)
		if withHead && r.HeadCommit != "" {
			line += ", head " + r.HeadCommit
		}
		line += fmt.Sprintf(", exit %d, %s", r.ExitCode, runDuration(r.DurationMS))
		lines = append(lines, line)
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("(%d earlier runs)", more))
	}
	return lines
}

func runDuration(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).String()
}

// stepMachineFacts is the live machine reading of the task's session: its
// cores, 5-minute load, and the test slot's holder, queue and core budget.
// The daemon reports it; the gateway keeps it in memory only.
