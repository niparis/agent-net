package gateway

import (
	"fmt"
	"strings"
	"time"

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
			lines = append(lines, runLines(runs, true)...)
		}
	}
	if failing := failedLastRevision(evidence, c.Revision); failing != "" {
		lines = append(lines, "failed last revision: "+failing)
		if runs := s.testRuns(c, c.Revision-1, true); len(runs) > 0 {
			lines = append(lines, "failed last revision runs:")
			lines = append(lines, runLines(runs, false)...)
			for _, command := range s.baseFailures(c, runs) {
				lines = append(lines, "failed on the default branch at "+c.BaseCommit+": "+command)
			}
		}
	}
	if s.machineFacts != nil {
		if facts := s.machineFacts(c, session); facts != "" {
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
	query := `SELECT command,head_commit,exit_code,duration_ms FROM delivery_test_runs
		WHERE change_id=? AND revision=?`
	if failedOnly {
		query += ` AND exit_code<>0`
	}
	query += ` ORDER BY seq`
	rows, err := s.db.Query(query, c.ID, revision)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var runs []protocol.TestRun
	for rows.Next() {
		var r protocol.TestRun
		if err := rows.Scan(&r.Command, &r.HeadCommit, &r.ExitCode, &r.DurationMS); err != nil {
			return nil
		}
		runs = append(runs, r)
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
	rows, err := s.db.Query(`SELECT r.command FROM delivery_test_runs r
		JOIN delivery_changes ch ON ch.id=r.change_id
		WHERE ch.project=? AND r.head_commit=? AND r.exit_code<>0`, c.Project, c.BaseCommit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	failed := map[string]bool{}
	for rows.Next() {
		var command string
		if err := rows.Scan(&command); err != nil {
			return nil
		}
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

// runLines formats the runs a task shows. The command is cut for the task; the
// stored record keeps the longer line.
func runLines(runs []protocol.TestRun, withHead bool) []string {
	shown := runs
	var more int
	if len(shown) > maxRunsShown {
		more = len(shown) - maxRunsShown
		shown = shown[more:]
	}
	lines := make([]string, 0, len(shown)+1)
	for _, r := range shown {
		line := "run: " + cleanTestRunText(r.Command, 300)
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
func (g *Gateway) stepMachineFacts(_ protocol.Change, session string) string {
	var node string
	if err := g.store.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, session).Scan(&node); err != nil || node == "" {
		return ""
	}
	entry, ok := g.usage.all()[node]
	if !ok || g.store.now().Sub(entry.at) > protocol.UsageStaleSeconds*time.Second {
		return ""
	}
	m := entry.rep.Machine
	if m.Cores <= 0 {
		return ""
	}
	lines := []string{fmt.Sprintf("machine: %d cores, 5-min load %.2f", m.Cores, m.Load[1])}
	if slot := entry.rep.TestSlot; slot != nil {
		lines = append(lines, testSlotFact(slot))
	}
	return strings.Join(lines, "\n")
}

// testSlotFact says who holds the test slot, who waits, and the core budget a
// suite gets. A session is named only by its agent-net name and ID.
func testSlotFact(slot *protocol.TestSlotUsage) string {
	var b strings.Builder
	if slot.Held {
		b.WriteString("test slot: held by ")
		b.WriteString(slotName(slot.HeldBy, slot.HeldByName))
		fmt.Fprintf(&b, ", budget %d cores", slot.Parallel)
	} else {
		fmt.Fprintf(&b, "test slot: free, budget %d cores", slot.Parallel)
	}
	if len(slot.Queued) > 0 {
		names := make([]string, 0, len(slot.Queued))
		for _, q := range slot.Queued {
			names = append(names, slotName(q.SessionID, q.Name))
		}
		b.WriteString("; queued: " + strings.Join(names, ", "))
	}
	return b.String()
}

func slotName(id, name string) string {
	switch {
	case name != "" && id != "":
		return name + " (" + id + ")"
	case name != "":
		return name
	case id != "":
		return id
	default:
		return "a session"
	}
}
