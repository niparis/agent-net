package daemon

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/redact"
)

// openCodePluginSteps is the file the worker's plugin writes its steps to, in
// the worker's folder. It is in the state folder because the OS sandbox binds
// that folder writable and the worker's own folder read-only
// (internal/daemon/ossandbox.go). The daemon passes the full path to the plugin
// in AGENT_NET_WORKER_STEPS_FILE (internal/daemon/worker_opencode.go).
const openCodePluginSteps = "state/plugin-steps"

// openCodeNotRegistered is the start error of an OpenCode worker whose session
// did not register in time. The plugin's steps say how far it got, and the
// error names the step it stopped at first: the owner's feed shows only the
// start of the text. A plugin that wrote no step never loaded: then OpenCode's
// own log in the worker's data folder may say why, and the setup hint is the
// next thing to check.
func (d *Daemon) openCodeNotRegistered(w *worker) error {
	d.wmu.Lock()
	pid, pgid, native, note := w.pid, w.pgid, w.nativeID, w.helloNote
	d.wmu.Unlock()
	steps := readOpenCodeSteps(filepath.Join(w.dir, openCodePluginSteps))
	if len(steps) == 0 && note == "" {
		logLines := openCodeLogErrors(filepath.Join(w.dir, "data"))
		logText := "OpenCode's log has no error lines"
		if len(logLines) > 0 {
			logText = "OpenCode's log says " + strings.Join(logLines, "; ")
		}
		d.Logf("worker %s: the agent-net plugin did not register session %s in time (pid %d, pgid %d); it wrote no step, so it did not load; %s", w.id, native, pid, pgid, logText)
		return fmt.Errorf("the agent-net plugin did not load in the worker. %s. Is the OpenCode plugin installed? Run `agent-net setup` on that machine", logText)
	}
	if len(steps) == 0 {
		// The plugin wrote no step, but its hello reached the daemon and was refused.
		d.Logf("worker %s: the agent-net plugin did not register session %s in time (pid %d, pgid %d); its last hello %s", w.id, native, pid, pgid, note)
		return fmt.Errorf("the agent-net plugin did not register the worker session in time: its hello %s", note)
	}
	// The plugin's steps include its own hello outcome, so the daemon's note
	// is not repeated here. The owner's feed cuts a line after about 40
	// characters at 80 columns, so the stage comes right after the start.
	stopped := "agent-net plugin stopped at " + steps[len(steps)-1]
	earlier := ""
	if len(steps) > 1 {
		earlier = "; earlier steps were: " + strings.Join(steps[:len(steps)-1], "; ")
	}
	d.Logf("worker %s: the agent-net plugin did not register session %s in time (pid %d, pgid %d); %s%s", w.id, native, pid, pgid, stopped, earlier)
	return errors.New(stopped + "; the worker session did not register in time" + earlier)
}

// forgetOpenCodePluginSteps removes the steps that an earlier server's plugin
// wrote in the worker's folder. A new server's plugin writes its own, so the
// daemon must never read the old ones: a resumed worker whose plugin never
// loads would otherwise show steps from a run that is over.
func forgetOpenCodePluginSteps(dir string) error {
	err := os.Remove(filepath.Join(dir, openCodePluginSteps))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// readOpenCodeSteps returns the plugin's steps, oldest change first, each with
// its clock time. The plugin keeps one line per step and rewrites a step in
// place when it changes, so the file order is the order the steps were first
// reached. The time sort puts the step that changed last at the end, and that
// is the one the start error names. A missing or unreadable file gives none.
func readOpenCodeSteps(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	type step struct {
		when time.Time
		text string
	}
	var found []step
	for _, line := range strings.Split(string(raw), "\n") {
		at, text, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		when, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			continue
		}
		found = append(found, step{when, fmt.Sprintf("%s (%s)", redact.Secrets(text), when.Local().Format("15:04:05"))})
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].when.Before(found[j].when) })
	steps := make([]string, len(found))
	for i, f := range found {
		steps[i] = f.text
	}
	return steps
}

// openCodeLogErrors returns the last error and warning lines of OpenCode's own
// log in a worker's data folder: the newest log file's last 64 KB, with secrets
// masked. OpenCode keeps its log at <data>/opencode/log.
func openCodeLogErrors(dataDir string) []string {
	dir := filepath.Join(dataDir, "opencode", "log")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var newest string
	var newestTime time.Time
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || filepath.Ext(e.Name()) != ".log" {
			continue
		}
		if newest == "" || info.ModTime().After(newestTime) {
			newest, newestTime = filepath.Join(dir, e.Name()), info.ModTime()
		}
	}
	if newest == "" {
		return nil
	}
	f, err := os.Open(newest)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	const tail = 64 << 10
	if st.Size() > tail {
		if _, err := f.Seek(st.Size()-tail, io.SeekStart); err != nil {
			return nil
		}
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !isOpenCodeErrorLine(line) {
			continue
		}
		clean := strings.Join(strings.Fields(openCodeNoise.ReplaceAllString(line, "")), " ")
		lines = append(lines, redact.Cut(redact.Secrets(clean), 400))
	}
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	return lines
}

// openCodeNoise matches the log fields that say nothing about an error: the
// clock, the run ID and the request trace. OpenCode writes logfmt lines, such
// as `timestamp=... level=WARN run=... message="failed to load plugin" cause="..."`.
var openCodeNoise = regexp.MustCompile(`(?:^|\s)(?:timestamp|run|role|http\.span)=\S+`)

// isOpenCodeErrorLine tells whether an OpenCode log line is an error or a
// warning. A plugin that fails to load is logged as a warning.
func isOpenCodeErrorLine(line string) bool {
	return strings.Contains(line, "level=ERROR") || strings.Contains(line, "level=WARN")
}
