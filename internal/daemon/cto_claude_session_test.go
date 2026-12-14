package daemon

// The CTO's Claude is a managed `claude --bg` session: discovery finds it, the
// Claude adapter delivers to it and reads it, and only its private folder and
// cto-mcp tell it apart from any other session.

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoPathNode is a node with a temporary Claude folder and no adapter, so a
// test hands discovery what it saw.
func ctoPathNode(t *testing.T, adapters ...Adapter) (*node, *testGateway) {
	t.Helper()
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	sessions := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	return startNode(t, g, nodeOpts{cmdline: "pi", detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, adapters...)
	}}), g
}

// writeCTOSessionFile writes the session file Claude Code keeps for pid, as the
// CTO's background job unless change says otherwise.
func writeCTOSessionFile(t *testing.T, d *Daemon, pid int, native, job string, change map[string]any) {
	t.Helper()
	sf := map[string]any{"pid": pid, "sessionId": native, "jobId": job, "kind": "bg", "status": "idle",
		"startedAt": time.Now().UnixMilli(), "name": ctoClaudeJobName, "cwd": filepath.Join(d.cfg.StateDir, "cto", "claude")}
	for k, v := range change {
		sf[k] = v
	}
	if err := os.MkdirAll(filepath.Join(d.cfg.StateDir, "cto", "claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sf)
	if err := os.WriteFile(filepath.Join(d.cfg.ClaudeSessionsDir, strconv.Itoa(pid)+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func ctoDiscovered(d *Daemon, pid int, native string) []protocol.SessionInfo {
	return []protocol.SessionInfo{{NativeID: native, PID: pid, Cwd: filepath.Join(d.cfg.StateDir, "cto", "claude"), Status: "idle", Mode: protocol.ModeBackground}}
}

// processChain starts depth shells, each the parent of the next, and returns
// the first and the last PID.
func processChain(t *testing.T, depth int) (int, int) {
	t.Helper()
	dir := t.TempDir()
	script, leaf := filepath.Join(dir, "chain.sh"), filepath.Join(dir, "leaf")
	// The command after the child keeps a shell from replacing itself with it.
	body := "if [ \"$1\" -gt 0 ]; then sh \"$0\" $(($1-1)) \"$2\"; :; else echo $$ > \"$2.tmp\"; mv \"$2.tmp\" \"$2\"; exec sleep 30; fi\n"
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, strconv.Itoa(depth-1), leaf)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	var last int
	eventually(t, "the process chain", func() bool {
		raw, err := os.ReadFile(leaf)
		last, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && last > 1
	})
	return cmd.Process.Pid, last
}

// A crashed job can leave its session file behind, and the system then gives
// its process ID to another process.
func TestCTOPeerRefusesAStaleSessionFileOnAReusedPID(t *testing.T) {
	n, _ := ctoPathNode(t)
	d := n.d
	child, grandchild := processChain(t, 2)
	token, ok := procToken(child)
	if !ok {
		t.Fatal("the child is not running")
	}
	hourAgo := time.Now().Add(-time.Hour).UnixMilli()

	check := func(what string, want bool, change map[string]any) {
		t.Helper()
		writeCTOSessionFile(t, d, child, "native", "job", change)
		if got := d.isCTOPeer(grandchild); got != want {
			t.Errorf("%s: admitted %v, want %v", what, got, want)
		}
	}
	check("another process's procStart", false, map[string]any{"procStart": "Mon Jan  2 15:04:05 2006"})
	check("a file written before this process started", false, map[string]any{"startedAt": hourAgo})
	check("a file that names no start at all", false, map[string]any{"startedAt": 0})
	check("this process's startedAt", true, nil)
	check("this process's procStart", true, map[string]any{"procStart": token, "startedAt": hourAgo})
	if runtime.GOOS == "darwin" {
		// Claude Code reads lstart with TZ=UTC.
		local, err := time.ParseInLocation(psStartLayout, token, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		check("this process's procStart in UTC", true, map[string]any{"procStart": local.UTC().Format(psStartLayout)})
	}
}

// The CTO's process tree is known from Claude's session file alone, so it
// holds right after a daemon restart, before discovery ran.
func TestCTOPeerIsAnAncestorWithTheCTOSessionFile(t *testing.T) {
	n, _ := ctoPathNode(t)
	d := n.d
	child, grandchild := processChain(t, 2)
	writeCTOSessionFile(t, d, child, "native", "job", nil)
	for name, pid := range map[string]int{"the job": child, "its child": grandchild} {
		if !d.isCTOPeer(pid) {
			t.Errorf("%s was refused", name)
		}
	}

	refused := func(what string, change map[string]any) {
		t.Helper()
		writeCTOSessionFile(t, d, child, "native", "job", change)
		if d.isCTOPeer(grandchild) {
			t.Errorf("%s was admitted", what)
		}
	}
	refused("an ordinary session", map[string]any{"cwd": t.TempDir()})
	refused("another session name", map[string]any{"name": "other"})
	refused("an interactive session", map[string]any{"kind": "interactive"})
	refused("an exited session", map[string]any{"status": "exited"})

	writeCTOSessionFile(t, d, child, "native", "job", nil)
	state := filepath.Join(filepath.Dir(d.cfg.ClaudeSessionsDir), "jobs", "job")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "state.json"), []byte(`{"state":"stopped"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if d.isCTOPeer(grandchild) {
		t.Error("a stopped job was admitted")
	}
	if err := os.Remove(filepath.Join(state, "state.json")); err != nil {
		t.Fatal(err)
	}

	if err := d.setCTOConversation("claude", "newer"); err != nil {
		t.Fatal(err)
	}
	if d.isCTOPeer(grandchild) {
		t.Error("a superseded conversation was admitted")
	}

	top, deep := processChain(t, claudeAncestorMax+2)
	writeCTOSessionFile(t, d, top, "newer", "job-deep", nil)
	if d.isCTOPeer(deep) {
		t.Errorf("a process more than %d parents below the job was admitted", claudeAncestorMax)
	}
}

// While a CTO Claude runs, a second session file cannot take its place as the
// root cto-mcp admits.
func TestCTOPeerRefusesASecondJobBesideTheRunningOne(t *testing.T) {
	n, _ := ctoPathNode(t)
	d := n.d
	first, second := startThrowaway(t, false), startThrowaway(t, false)
	writeCTOSessionFile(t, d, first.pid, "native", "job", nil)
	d.SetSessions("claude", ctoDiscovered(d, first.pid, "native"))
	writeCTOSessionFile(t, d, second.pid, "native", "forged", nil)
	d.SetSessions("claude", append(ctoDiscovered(d, second.pid, "native"), ctoDiscovered(d, first.pid, "native")...))
	if !d.isCTOPeer(first.pid) {
		t.Error("the running CTO was refused")
	}
	if d.isCTOPeer(second.pid) {
		t.Error("a second job was admitted beside the running CTO")
	}
}

// Discovery, not a watcher of its own, says whether the CTO's Claude runs.
func TestClaudeCTOPresenceFollowsDiscovery(t *testing.T) {
	n, g := ctoPathNode(t)
	d := n.d
	if err := d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		a, _, err := g.gw.Store().Agent(d.ctoSessionID())
		if err != nil {
			t.Fatal(err)
		}
		return a.Status
	}
	job := startThrowaway(t, false)
	writeCTOSessionFile(t, d, job.pid, "native", "job", nil)
	d.SetSessions("claude", ctoDiscovered(d, job.pid, "native"))
	if !d.ctoRunning() {
		t.Fatal("a discovered CTO is not running")
	}
	eventually(t, "the CTO shown idle", func() bool { return status() == "idle" })
	d.mu.Lock()
	_, registered := d.sessions[key("claude", "native")]
	d.mu.Unlock()
	if registered {
		t.Fatal("the CTO's conversation is listed as a second session")
	}

	_ = job.cmd.Process.Kill()
	<-job.done
	d.SetSessions("claude", nil)
	if d.ctoRunning() {
		t.Fatal("a gone CTO is still running")
	}
	eventually(t, "the CTO shown dormant", func() bool { return status() == "dormant" })
}

// Each part of the daemon that asks "is this the CTO" knows the discovered job.
func TestClaudeCTOIsRecognisedOnceDiscovered(t *testing.T) {
	n, _ := ctoPathNode(t)
	d := n.d
	job := startThrowaway(t, false)
	writeCTOSessionFile(t, d, job.pid, "native", "job-cto", nil)
	d.SetSessions("claude", ctoDiscovered(d, job.pid, "native"))
	if !d.IsClaudeCTOJob("job-cto") || d.IsClaudeCTOJob("job-other") || d.IsClaudeCTOJob("") {
		t.Error("IsClaudeCTOJob does not know the CTO's job")
	}
	if !d.isClaudeCTONative("native") || d.isClaudeCTONative("other") || d.isClaudeCTONative("") {
		t.Error("isClaudeCTONative does not know the CTO's conversation")
	}
	if !d.insideSession(job.pid) {
		t.Error("the CTO's process passed the owner gate")
	}
	if !d.isCTOHarnessProcess(job.pid) || d.isCTOHarnessProcess(os.Getpid()) {
		t.Error("isCTOHarnessProcess does not know the CTO's process")
	}
}

// readingClaude is the fake Claude adapter with a conversation reader and the
// enter ref of its real one.
type readingClaude struct {
	*fsClaudeAdapter
	mu      sync.Mutex
	pages   map[string]protocol.TextPage
	refs    string
	queries []protocol.SessionInfo
}

func (a *readingClaude) Text(_ context.Context, info protocol.SessionInfo, _ protocol.TextQuery) (protocol.TextPage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queries = append(a.queries, info)
	page, ok := a.pages[info.NativeID]
	if !ok {
		return protocol.TextPage{}, fmt.Errorf("no transcript: %w", fs.ErrNotExist)
	}
	return page, nil
}

func (a *readingClaude) EnterRef(string) (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refs == "" {
		return "", ""
	}
	return "bg", a.refs
}

// The CTO's timeline is the Claude adapter's reading of the conversation, with
// the CTO's graph actions merged in by time.
func TestClaudeCTOTimelineComesFromTheAdapter(t *testing.T) {
	a := &readingClaude{fsClaudeAdapter: &fsClaudeAdapter{}, pages: map[string]protocol.TextPage{}}
	a.fsClaudeAdapter.dir = t.TempDir()
	n, _ := ctoPathNode(t, a)
	d := n.d
	ctx := context.Background()
	harness := "claude"
	cliClient(t, n).mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	if err := d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	read := func() protocol.TextPage {
		t.Helper()
		page, err := d.ctoTextPage(ctx, protocol.TextQuery{SessionID: d.ctoSessionID()})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := read(); len(page.Entries) != 0 {
		t.Fatalf("no conversation: %+v", page.Entries)
	}
	if err := d.setCTOConversation("claude", "native"); err != nil {
		t.Fatal(err)
	}
	if page := read(); len(page.Entries) != 0 {
		t.Fatalf("a conversation with no transcript yet: %+v", page.Entries)
	}

	a.mu.Lock()
	a.pages["native"] = protocol.TextPage{Entries: []protocol.TextEntry{
		{Cursor: "0:0", Time: 1000, Role: protocol.RoleUser, Text: protocol.GlobalCharterHeading + "\nrule\n\nhello"},
		{Cursor: "90:0", Time: 3000, Role: protocol.RoleToolCall, Tool: "Bash", Text: "Bash: ls"},
		{Cursor: "180:0", Time: 4000, Role: protocol.RoleAssistant, Text: "done"},
	}}
	a.mu.Unlock()
	if _, err := d.st.db.Exec(`INSERT INTO cto_actions(session_id,harness,text,at) VALUES('native','claude','added a node',?)`, int64(2000*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range read().Entries {
		got = append(got, fmt.Sprintf("%d %s %q %q", e.Time, e.Role, e.Tool, e.Text))
	}
	want := []string{
		`1000 user "" "hello"`,
		`2000 assistant "cto_action" "added a node"`,
		`3000 tool_call "Bash" "Bash: ls"`,
		`4000 assistant "" "done"`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("timeline:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if page := read(); page.Entries[0].Cursor != "0:0" {
		t.Errorf("an entry's cursor = %q, want the transcript's, which a later read keeps", page.Entries[0].Cursor)
	}
	a.mu.Lock()
	last := a.queries[len(a.queries)-1]
	a.mu.Unlock()
	if last.NativeID != "native" || last.Cwd != filepath.Join(d.cfg.StateDir, "cto", "claude") {
		t.Errorf("read asked for %+v", last)
	}
}
