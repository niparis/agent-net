package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

// Paths in the Project field of the New session form
// (docs/design/start-sessions.md, build plan part 10). The form only shapes a
// path. The daemon checks the folder on the machine that starts the session and
// answers with needs_create, needs_trust or a refusal, so these tests answer
// the start the way the daemon does.

// pathModel opens the form with a home folder the test controls, so ~ paths
// are stable and never touch the real home folder.
func pathModel(t *testing.T, w, h int) (Model, *fakeSource, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude-config"))
	m, src := workerModel(w, h)
	m.home = home
	m = selectID(m, "s_0000000000000002") // strategies, idle, project folder free
	m, _ = press(m, sessionKey())
	return m, src, home
}

func setProjectValue(m *Model, value string) {
	m.sform.in[sProject].SetValue(value)
}

func gitFolder(t *testing.T, home, rel string) string {
	t.Helper()
	dir := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func plainFolder(t *testing.T, home, rel string) string {
	t.Helper()
	dir := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// needsCreate is the daemon's answer to a start of a folder that is not there.
func needsCreate(path, project, harness string) protocol.StartedSession {
	return protocol.StartedSession{ID: "start_1", Status: "needs_create", NodeID: "n_mac",
		Hostname: "Mac", Harness: harness, Project: project, Path: path, StartedAt: t0.Unix()}
}

// sendStart presses Enter and runs the start the form returns.
func sendStart(t *testing.T, m Model) Model {
	t.Helper()
	m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter gave no command")
	}
	m, _ = press2(m, cmd())
	return m
}

func TestNewSessionTypedPathStartsThere(t *testing.T) {
	m, src, home := pathModel(t, 120, 34)
	gitFolder(t, home, "code/garden")
	setProjectValue(&m, "~/code/garden")
	m.sform.in[sHarness].SetValue("claude")
	src.sessionStart = startedSession("garden", "claude")

	m = sendStart(t, m)
	if len(src.sessionStarts) != 1 {
		t.Fatalf("session_start asked %+v", src.sessionStarts)
	}
	req := src.sessionStarts[0]
	if req.Path != "~/code/garden" || req.Project != "" {
		t.Fatalf("a typed path sent %+v, want path ~/code/garden and no project", req)
	}
	if req.Create || req.TrustClaude {
		t.Fatalf("an existing folder asked for create or trust: %+v", req)
	}
}

// Open question 5: a bare name that is no project goes under the folder that
// holds most registered projects on the machine.
func TestNewSessionBareNameGoesUnderTheProjectsFolder(t *testing.T) {
	m, src, home := pathModel(t, 120, 34)
	for i := range m.snap.Projects {
		m.snap.Projects[i].Path = filepath.Join(home, "code", m.snap.Projects[i].Name)
	}
	setProjectValue(&m, "garden-planner")
	m.sform.in[sHarness].SetValue("pi")
	want := filepath.Join(home, "code", "garden-planner")
	src.sessionStart = needsCreate(want, "garden-planner", "pi")

	m = sendStart(t, m)
	if m.sessionPending == nil || m.sessionPending.kind != askCreateFolder {
		t.Fatalf("the daemon's create answer did not ask: pending %+v", m.sessionPending)
	}
	if req := src.sessionStarts[0]; req.Path != want || req.Create {
		t.Fatalf("bare name sent %+v, want %q without create", req, want)
	}
	if view := m.testView(); !strings.Contains(view, "Create ~/code/garden-planner on Mac and run git init?") {
		t.Fatalf("the create question does not show the folder:\n%s", view)
	}
}

func TestNewSessionMissingFolderAsksBeforeCreating(t *testing.T) {
	for _, no := range []tea.KeyPressMsg{{Code: tea.KeyEsc}, {Text: "n", Code: []rune("n")[0]}} {
		t.Run(no.String(), func(t *testing.T) {
			m, src, home := pathModel(t, 120, 34)
			target := filepath.Join(home, "code", "garden-planner")
			setProjectValue(&m, "~/code/garden-planner")
			m.sform.in[sHarness].SetValue("pi")
			src.sessionStart = needsCreate(target, "garden-planner", "pi")

			m = sendStart(t, m)
			if m.sessionPending == nil || m.sessionPending.kind != askCreateFolder {
				t.Fatalf("pending %+v, want the create question", m.sessionPending)
			}
			view := m.testView()
			for _, want := range []string{"Create ~/code/garden-planner on Mac and run git init?", confirmHint} {
				if !strings.Contains(view, want) {
					t.Errorf("the create question does not show %q:\n%s", want, view)
				}
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("the folder exists before the owner said yes: %v", err)
			}

			m, cmd := press(m, no)
			if cmd != nil || m.sessionPending != nil || len(src.sessionStarts) != 1 {
				t.Fatalf("no still sent a start: cmd %v pending %+v asks %+v", cmd != nil, m.sessionPending, src.sessionStarts)
			}
			if !strings.Contains(m.notice.text, "Not created") {
				t.Fatalf("no did not say so: notice %q", m.notice.text)
			}
		})
	}
}

func TestNewSessionMissingFolderIsCreatedOnlyAfterYes(t *testing.T) {
	m, src, home := pathModel(t, 120, 34)
	target := filepath.Join(home, "code", "garden-planner")
	setProjectValue(&m, "~/code/garden-planner")
	m.sform.in[sHarness].SetValue("claude")
	src.sessionStart = needsCreate(target, "garden-planner", "claude")

	m = sendStart(t, m) // the daemon asks
	m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("yes gave no command")
	}
	if m.mode != modeNormal || m.sessionPending != nil {
		t.Fatalf("yes kept the question: mode %v pending %+v", m.mode, m.sessionPending)
	}
	src.sessionStart = startedSession("garden-planner", "claude")
	m, _ = press2(m, cmd())
	if len(src.sessionStarts) != 2 {
		t.Fatalf("asks %+v, want the start and the create retry", src.sessionStarts)
	}
	if req := src.sessionStarts[1]; req.Path != "~/code/garden-planner" || !req.Create {
		t.Fatalf("yes sent %+v, want the typed path with create", req)
	}
}

// The form refuses a path it can read as wrong without the disk: a relative
// path. A folder outside home is the daemon's answer, shown after Enter.
func TestNewSessionRelativePathIsRefusedBeforeSending(t *testing.T) {
	m, src, _ := pathModel(t, 80, 24)
	setProjectValue(&m, "code/garden")
	m.sform.in[sHarness].SetValue("pi")
	if view := m.testView(); !strings.Contains(strings.ToLower(view), "absolute or start with ~") {
		t.Fatalf("the form does not refuse a relative path:\n%s", view)
	}
	m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd != nil || len(src.sessionStarts) != 0 {
		t.Fatalf("a refused path was sent: cmd %v asks %+v", cmd != nil, src.sessionStarts)
	}
	if m.mode != modeSessionForm {
		t.Fatalf("the form closed on a refused path: %v", m.mode)
	}
}

func TestNewSessionPathOutsideHomeIsAnsweredByTheDaemon(t *testing.T) {
	m, src, _ := pathModel(t, 80, 24)
	setProjectValue(&m, "/etc/agent-net-garden")
	m.sform.in[sHarness].SetValue("pi")
	src.sessionErr = errors.New("the path is outside your home folder: /etc/agent-net-garden")

	m = sendStart(t, m)
	if len(src.sessionStarts) != 1 || src.sessionStarts[0].Path != "/etc/agent-net-garden" {
		t.Fatalf("asks %+v, want the path sent once", src.sessionStarts)
	}
	if !strings.Contains(m.notice.text, "outside your home folder") {
		t.Fatalf("the daemon's refusal is not shown: notice %q", m.notice.text)
	}
}

// The busy default belongs to the project the form opened on. Once the owner
// types a path, that folder is not the busy one, so the default goes.
func TestNewSessionTypedPathDropsTheBusyWorktreeDefault(t *testing.T) {
	m, _ := workerModel(120, 34)
	m = selectID(m, "s_0000000000000001") // tenebrae, busy in the project folder
	m, _ = press(m, sessionKey())
	if m.sform.folder != protocol.FolderWorktree {
		t.Fatalf("busy folder default %q, want a new worktree", m.sform.folder)
	}

	m.sform.in[sProject].SetValue("")
	m = focusSessionField(m, sProject)
	m = typeText(m, "~/code/notes")
	if m.sform.folder != protocol.FolderProject {
		t.Fatalf("a typed path kept the worktree default: %q", m.sform.folder)
	}
	if view := m.testView(); strings.Contains(view, "busy in the project folder") {
		t.Fatalf("the busy reason is still shown for a typed path:\n%s", view)
	}
}

// The View reads nothing from the disk: the same frame shows whether or not the
// folder is there, and the daemon checks the folder when the owner starts.
func TestNewSessionViewReadsNoFiles(t *testing.T) {
	m, _, home := pathModel(t, 120, 34)
	dir := gitFolder(t, home, "code/garden")
	setProjectValue(&m, "~/code/garden")
	m.sform.in[sHarness].SetValue("claude")
	before := m.testView()

	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if after := m.testView(); after != before {
		t.Fatalf("the form changed when the folder went away, so View reads the disk:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestNewSessionClaudeTrustQuestion(t *testing.T) {
	needsTrust := func(dir string) protocol.StartedSession {
		return protocol.StartedSession{ID: "start_1", Status: "needs_trust",
			NodeID: "n_mac", Hostname: "Mac", Harness: "claude", Project: "garden", Path: dir, StartedAt: t0.Unix()}
	}

	t.Run("no", func(t *testing.T) {
		m, src, home := pathModel(t, 120, 34)
		dir := gitFolder(t, home, "code/garden")
		setProjectValue(&m, "~/code/garden")
		m.sform.in[sHarness].SetValue("claude")
		src.sessionStart = needsTrust(dir)

		m = sendStart(t, m)
		if m.sessionPending == nil || m.sessionPending.kind != askTrustClaude {
			t.Fatalf("no trust question: pending %+v", m.sessionPending)
		}
		view := m.testView()
		for _, want := range []string{"Trust ~/code/garden for Claude Code?", confirmHint} {
			if !strings.Contains(view, want) {
				t.Errorf("the trust question does not show %q:\n%s", want, view)
			}
		}
		m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if cmd != nil || m.sessionPending != nil || len(src.sessionStarts) != 1 {
			t.Fatalf("no still started: cmd %v pending %+v asks %+v", cmd != nil, m.sessionPending, src.sessionStarts)
		}
		if !strings.Contains(m.notice.text, "does not trust this folder") {
			t.Fatalf("no trust notice %q", m.notice.text)
		}
	})

	t.Run("yes", func(t *testing.T) {
		m, src, home := pathModel(t, 120, 34)
		dir := gitFolder(t, home, "code/garden")
		setProjectValue(&m, "~/code/garden")
		m.sform.in[sHarness].SetValue("claude")
		src.sessionStart = needsTrust(dir)

		m = sendStart(t, m)
		m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if cmd == nil {
			t.Fatal("yes gave no command")
		}
		src.sessionStart = startedSession("garden", "claude")
		m, _ = press2(m, cmd())
		if len(src.sessionStarts) != 2 {
			t.Fatalf("asks %+v, want the start and the trusted retry", src.sessionStarts)
		}
		if !src.sessionStarts[1].TrustClaude || src.sessionStarts[1].Path != "~/code/garden" {
			t.Fatalf("yes sent %+v", src.sessionStarts[1])
		}
	})
}

func TestNewSessionRemoteMissingPathAsksAfterTheMachineChecks(t *testing.T) {
	m, src, _ := pathModel(t, 120, 34)
	setProjectValue(&m, "~/code/far@build-vm")
	m.sform.in[sHarness].SetValue("pi")
	src.sessionStart = protocol.StartedSession{ID: "start_r", Status: "needs_create",
		NodeID: "n_vm", Hostname: "build-vm", Harness: "pi", Project: "far", Path: "/srv/n/code/far"}

	m = sendStart(t, m)
	if len(src.sessionStarts) != 1 {
		t.Fatalf("asks %+v", src.sessionStarts)
	}
	if req := src.sessionStarts[0]; req.NodeID != "n_vm" || req.Path != "~/code/far" || req.Create {
		t.Fatalf("remote path sent %+v", req)
	}
	if m.sessionPending == nil || m.sessionPending.kind != askCreateFolder {
		t.Fatalf("the remote machine's missing folder did not ask: %+v", m.sessionPending)
	}
	if view := m.testView(); !strings.Contains(view, "Create /srv/n/code/far on build-vm and run git init?") {
		t.Fatalf("the remote create question is missing:\n%s", view)
	}

	src.sessionStart = startedSession("far", "pi")
	m, cmd := press(m, tea.KeyPressMsg{Text: "y", Code: []rune("y")[0]})
	if cmd == nil {
		t.Fatal("yes gave no command")
	}
	m, _ = press2(m, cmd())
	if len(src.sessionStarts) != 2 {
		t.Fatalf("asks %+v", src.sessionStarts)
	}
	if req := src.sessionStarts[1]; req.NodeID != "n_vm" || req.Path != "~/code/far" || !req.Create {
		t.Fatalf("remote yes sent %+v", req)
	}
}

func TestNewSessionPathGoldens(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		name := func(s string) string { return "view_" + itoa(size.w) + "x" + itoa(size.h) + "_" + s }

		m, src, home := pathModel(t, size.w, size.h)
		gitFolder(t, home, "code/garden")
		setProjectValue(&m, "~/code/garden-planner")
		m.sform.in[sHarness].SetValue("pi")
		src.sessionStart = needsCreate(filepath.Join(home, "code", "garden-planner"), "garden-planner", "pi")
		m = sendStart(t, m)
		golden(t, name("new_session_create_confirm"), m.testView())
	}
}

func TestNewSessionPathTrustGoldens(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		name := func(s string) string { return "view_" + itoa(size.w) + "x" + itoa(size.h) + "_" + s }

		m, src, home := pathModel(t, size.w, size.h)
		m = quietFixtures(m)
		dir := gitFolder(t, home, "code/garden")
		setProjectValue(&m, "~/code/garden")
		m.sform.in[sHarness].SetValue("claude")
		src.sessionStart = protocol.StartedSession{ID: "start_1", Status: "needs_trust",
			NodeID: "n_mac", Hostname: "Mac", Harness: "claude", Project: "garden", Path: dir, StartedAt: t0.Unix()}
		m = sendStart(t, m)
		golden(t, name("new_session_trust_confirm"), m.testView())
	}
}
