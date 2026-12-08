package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// typedLineLimit is the longest command agent-net types into a herdr pane. macOS
// cuts a typed line at 1024 bytes (MAX_CANON). The margin is for the echo of the
// shell prompt.
const typedLineLimit = 900

// TestTypedPaneLinesStayUnderMacLimit builds each launch and view that types a
// command into a pane, with inputs as large as the owner's real ones, and fails
// when a typed line is over typedLineLimit. A value that grows with the owner's
// data must go to the pane's environment file, which sets the whole argument
// list, so the typed line does not grow with the number of arguments.
func TestTypedPaneLinesStayUnderMacLimit(t *testing.T) {
	for _, k := range []struct {
		name  string
		typed func(t *testing.T)
	}{
		{"owner agy start", typedAgyStart},
		{"owner agy resume", typedAgyResume},
		{"owner Pi start", typedPiStart(12)},
		{"owner Pi start with 40 skill folders", typedPiStart(40)},
		{"owner Pi resume", typedPiResume},
		{"Claude view", typedClaudeView},
		{"worker view", typedWorkerView},
		{"Codex view", typedCodexView},
		{"OpenCode and CTO view", typedOpenCodeView},
	} {
		t.Run(k.name, func(t *testing.T) {
			_, log := fakeOpenHerdr(t)
			k.typed(t)
			cmd := herdrPaneCommand(t, log)
			t.Logf("the typed line is %d bytes", len(cmd))
			if len(cmd) > typedLineLimit {
				t.Fatalf("the typed line is %d bytes, over %d:\n%s", len(cmd), typedLineLimit, cmd)
			}
		})
	}
}

// typedAgyStart is an owner agy start with a 4 KB first message, under an owner
// allow list of 300 rules and a long state folder.
func typedAgyStart(t *testing.T) {
	d := typedAgyDaemon(t)
	r := protocol.StartedSession{ID: "st_typed", Harness: "agy", Project: "shop", Path: typedProjectPath(t), Status: "starting"}
	if _, err := d.launchOwnerAgy(r, startFirstMessage{Text: trickyFirstMessage(), ByOwner: true}, "", "", "", false, true); err != nil {
		t.Fatal(err)
	}
}

func typedAgyResume(t *testing.T) {
	d := typedAgyDaemon(t)
	r := protocol.StartedSession{ID: "st_typed", Harness: "agy", Project: "shop", Path: typedProjectPath(t), Status: "starting"}
	if _, err := d.launchOwnerAgy(r, startFirstMessage{}, "conv-typed", "", "", false, true); err != nil {
		t.Fatal(err)
	}
}

// typedPiStart is an owner Pi start with a 4 KB first message, a project name of
// 100 bytes and the given number of skill folders on a long state path.
func typedPiStart(skills int) func(t *testing.T) {
	return func(t *testing.T) {
		d := typedPiDaemon(t, skills)
		r := protocol.StartedSession{ID: "st_pi", Harness: "pi", Project: strings.Repeat("shop-", 20), Path: typedProjectPath(t), Status: "starting"}
		if _, err := d.launchOwnerPi(r, startFirstMessage{Text: trickyFirstMessage()}, "", "", "", false); err != nil {
			t.Fatal(err)
		}
	}
}

func typedPiResume(t *testing.T) {
	d := typedPiDaemon(t, 12)
	r := protocol.StartedSession{ID: "st_pi", Harness: "pi", Project: strings.Repeat("shop-", 20), Path: typedProjectPath(t), Status: "starting"}
	if _, err := d.launchOwnerPi(r, startFirstMessage{}, "pi-typed", "", "", false); err != nil {
		t.Fatal(err)
	}
}

// typedClaudeView is the Enter plan of a Claude background job, hosted in
// agent-net's herdr.
func typedClaudeView(t *testing.T) {
	plan := claudeAttachPlan(protocol.EnterPlan{Dir: typedProjectPath(t), Host: "build-box"}, "/opt/tools/bin/claude", typedJobID, typedLongName)
	(&Daemon{}).viewPlan("claude:"+typedJobID, typedLongName, true, plan)
}

// typedWorkerView is a worker's view asked from another machine with a herdr
// client, which agent-net hosts in its own herdr.
func typedWorkerView(t *testing.T) {
	base := claudeAttachPlan(protocol.EnterPlan{Dir: typedProjectPath(t), Host: "build-box"}, "/opt/tools/bin/claude", typedJobID, typedLongName)
	(&Daemon{}).sessionView(protocol.EnterRequest{SessionID: "ses_worker", HerdrClient: true}, typedLongName, true, base)
}

func typedCodexView(t *testing.T) {
	d := &Daemon{cfg: Config{CodexHome: typedStateDir(t)}}
	r := protocol.StartedSession{SessionID: "ses_codex", NativeID: typedThreadID, Project: typedLongName, Path: typedProjectPath(t), Hostname: "build-box"}
	d.viewPlan(r.SessionID, r.Project, true, d.codexViewPlan("/opt/tools/bin/codex", r))
}

// typedOpenCodeView attaches to an OpenCode session on its server. The CTO's
// plan has the same shape: a binary, two flags, an ID and a local URL.
func typedOpenCodeView(t *testing.T) {
	r := protocol.StartedSession{NativeID: "ses_" + strings.Repeat("a", 24), Path: typedProjectPath(t), Hostname: "build-box"}
	plan := openCodeAttachPlan("/opt/tools/bin/opencode", "http://127.0.0.1:4096", r.NativeID, "password", r)
	(&Daemon{}).viewPlan(r.NativeID, typedLongName, true, plan)
}

const (
	typedJobID    = "3f2a9c1e"
	typedThreadID = "0f8c2d4e-6b1a-4c3d-9e2f-7a6b5c4d3e2f"
	typedLongName = "legion and legends lead for the owner's long-running review of every skill"
)

// typedAgyDaemon is the daemon of an owner agy start, with the owner's allow
// list at 300 rules and a state folder of a long path.
func typedAgyDaemon(t *testing.T) *Daemon {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(agyUserSettingsPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	var rules []string
	for i := range 300 {
		rules = append(rules, fmt.Sprintf("mcp(owner-server-%03d/*)", i))
	}
	file, err := json.Marshal(map[string]any{"permissions": map[string]any{"allow": rules}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyUserSettingsPath(), file, 0o600); err != nil {
		t.Fatal(err)
	}
	d, _ := bareAgyDaemon(t, fakeBin(t, "agy"))
	d.cfg.StateDir = typedStateDir(t)
	return d
}

// typedPiDaemon is the daemon of a Pi start that has the given number of skill
// folders on a long state path.
func typedPiDaemon(t *testing.T, skills int) *Daemon {
	t.Helper()
	g := &skillFolderGateway{folder: protocol.SkillFolder{Level: "repo", Scope: "shop"}}
	for i := range skills {
		g.folder.Skills = append(g.folder.Skills, addSkill(t, g, fmt.Sprintf("project-skill-%02d-review", i), 1, "skill body"))
	}
	d, _ := skillFolderDaemon(t, g)
	d.cfg.StateDir = typedStateDir(t)
	// A real install runs pi from a short path. A test folder would add its
	// long name to every typed line, so the path is set here.
	d.cfg.HarnessPaths = map[string]string{"pi": "/opt/tools/bin/pi"}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctoCtx = ctx
	t.Cleanup(func() { cancel(); d.wg.Wait() })
	return d
}

// typedStateDir is a state folder with a path as long as a real home folder
// makes one. The agy settings file is named under it.
func typedStateDir(t *testing.T) string {
	return filepath.Join(t.TempDir(), strings.Repeat("agent-net-state-", 8))
}

// typedProjectPath is a project folder with a long path.
func typedProjectPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), strings.Repeat("projects-", 6), "shop-worktree")
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestTypedPaneLineRunsArgumentsExactly runs the typed line as the pane's shell
// does. The arguments are the ones a user can type into a name, a prompt or a
// path: spaces, quotes, $, backticks, a newline and an empty word. The program
// must get each word as it was, and the environment file must be gone after it.
func TestTypedPaneLineRunsArgumentsExactly(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "argv")
	prog := filepath.Join(dir, "prog")
	writeExecutable(t, prog, "#!/bin/sh\nprintf '%s\\0' \"$@\" > "+shellQuote(out)+"\n")
	words := []string{"two words", "it's \"quoted\"", "$HOME `id` $(id)", "line one\nline two", "", `back\slash;&|<>*?#~!`, "  padded  "}
	plan := protocol.EnterPlan{Argv: append([]string{prog}, words...), Dir: dir}
	(&Daemon{}).viewPlan("k:exact", "exact", true, plan)

	cmd := paneCommand(t, log)
	envFile := paneEnvFile(t, log)
	run := exec.Command("sh", "-c", cmd)
	run.Env = append(os.Environ(), "HERDR_SOCKET_PATH=")
	if b, err := run.CombinedOutput(); err != nil {
		t.Fatalf("typed line failed: %v\n%s", err, b)
	}
	got := strings.Split(string(mustRead(t, out)), "\x00")
	if got[len(got)-1] != "" {
		t.Fatalf("the program output does not end in a NUL: %q", got)
	}
	if got = got[:len(got)-1]; !slices.Equal(got, words) {
		t.Fatalf("the program got %q, want %q", got, words)
	}
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatalf("the pane left its environment file behind: %v", err)
	}
}
