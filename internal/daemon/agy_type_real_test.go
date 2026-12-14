package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// TestAgyTypeRealPane measures the agy typing path on the real agy 1.5.21 in a
// herdr server the test starts in a temporary config folder, never the
// owner's. It shows three things:
//
//   - the old path, one send-text of a 2000 character message, is slow: the
//     tail of the message appears after several seconds;
//   - the new paste path reaches the same agy as one paste, in one event;
//   - a half-typed draft in agy's input box makes typeInPane refuse to type,
//     and the owner's words stay as they were.
//
// It never presses Enter on a non-empty box: that would start a model turn.
// The unit tests with the fake herdr cover the bytes and the one Enter.
// scripts/agy-type-proof.sh runs it and keeps the frames.
func TestAgyTypeRealPane(t *testing.T) {
	herdrBin := os.Getenv("AGENT_NET_HERDR_BIN")
	agyBin := os.Getenv("AGENT_NET_AGY_BIN")
	proofHome := os.Getenv("AGENT_NET_PROOF_HOME")
	if !filepath.IsAbs(herdrBin) || !isExecutable(herdrBin) || !filepath.IsAbs(agyBin) || !isExecutable(agyBin) || !filepath.IsAbs(proofHome) {
		t.Skip("set AGENT_NET_HERDR_BIN, AGENT_NET_AGY_BIN and AGENT_NET_PROOF_HOME to run against the real agy in herdr (scripts/agy-type-proof.sh)")
	}
	// TestMain gives every test a fake home. The real agy reads its sign-in
	// from the owner's home, so the proof script passes it in.
	t.Setenv("HOME", proofHome)
	root := os.Getenv("AGENT_NET_PROOF_ROOT")
	if root == "" {
		root = t.TempDir()
	} else if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// herdr keeps its socket under the config folder, and a socket path has a
	// low limit. The proof script gives a short root.
	xdg := filepath.Join(root, "xdg")
	if err := os.MkdirAll(filepath.Join(xdg, "herdr"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "onboarding = false\n\n[ui]\nsidebar_start_collapsed = true\nsidebar_collapsed_mode = \"hidden\"\n"
	if err := os.WriteFile(filepath.Join(xdg, "herdr", "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	// TestMain gives every test a fake shell. herdr panes run SHELL.
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("PS1", "$ ")

	const session = "agy-type-proof"
	server := exec.Command(herdrBin, "--session", session, "server")
	server.Env = herdrCleanEnv()
	server.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	go server.Wait()
	t.Cleanup(func() {
		stop := exec.Command(herdrBin, "--session", session, "server", "stop")
		stop.Env = herdrCleanEnv()
		_ = stop.Run()
	})
	herdr := func(args ...string) (string, error) {
		out, err := exec.Command(herdrBin, append([]string{"--session", session}, args...)...).CombinedOutput()
		return string(out), err
	}
	waitFor(t, "the test herdr server", 10*time.Second, func() bool {
		_, err := herdr("pane", "list")
		return err == nil
	})
	socket := herdrSocketOf(t, herdr, session)

	var workspaces []string
	t.Cleanup(func() {
		for _, id := range workspaces {
			_, _ = herdr("workspace", "close", id)
		}
	})
	screen := func(pane string, format string) string {
		out, _ := herdr("pane", "read", pane, "--source", "visible", "--format", format)
		return out
	}
	plain := func(s string) string {
		return ansiEscape.ReplaceAllString(strings.ReplaceAll(s, "\r", ""), "")
	}
	openAgy := func(label string) (string, int) {
		work := filepath.Join(root, "work-"+label)
		if err := os.MkdirAll(work, 0o700); err != nil {
			t.Fatal(err)
		}
		out, err := herdr("workspace", "create", "--cwd", work, "--label", label)
		if err != nil {
			t.Fatalf("workspace create: %v\n%s", err, out)
		}
		var created struct {
			Result struct {
				RootPane struct {
					PaneID string `json:"pane_id"`
				} `json:"root_pane"`
				Workspace struct {
					WorkspaceID string `json:"workspace_id"`
				} `json:"workspace"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(out), &created) != nil || created.Result.RootPane.PaneID == "" {
			t.Fatalf("workspace create answer %q", out)
		}
		pane := created.Result.RootPane.PaneID
		workspaces = append(workspaces, created.Result.Workspace.WorkspaceID)
		if out, err := herdr("pane", "run", pane, agyBin); err != nil {
			t.Fatalf("pane run agy: %v\n%s", err, out)
		}
		// agy writes its startup log first and paints its box on the next key.
		waitFor(t, "the agy process", 30*time.Second, func() bool {
			out, _ := herdr("pane", "process-info", "--pane", pane)
			return strings.Contains(out, `"name":"agy"`)
		})
		// An Enter sent while agy is still starting is discarded, so wait for
		// the log to stop changing, then send it.
		last, stable := "", 0
		waitFor(t, "agy's startup log to settle", 60*time.Second, func() bool {
			s := screen(pane, "text")
			if s == last {
				stable++
			} else {
				last, stable = s, 0
			}
			return stable >= 20
		})
		_, _ = herdr("pane", "send-keys", pane, "enter")
		waitFor(t, "agy's input box", 40*time.Second, func() bool {
			s := plain(screen(pane, "text"))
			if strings.Contains(s, "not signed in") {
				t.Fatalf("agy is not signed in:\n%s", s)
			}
			return strings.Count(s, "──") >= 2 && !agyInputHasDraft(screen(pane, "ansi"))
		})
		out, err = herdr("pane", "process-info", "--pane", pane)
		if err != nil {
			t.Fatalf("process-info: %v", err)
		}
		var info struct {
			Result struct {
				Info struct {
					Procs []struct {
						PID  int    `json:"pid"`
						Name string `json:"name"`
					} `json:"foreground_processes"`
				} `json:"process_info"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(out), &info) != nil {
			t.Fatalf("process-info answer %q", out)
		}
		for _, p := range info.Result.Info.Procs {
			if p.Name == "agy" {
				return pane, p.PID
			}
		}
		t.Fatalf("no agy process in pane %s: %s", pane, out)
		return "", 0
	}
	paneSize := func(pane string) (int, int) {
		out, err := herdr("api", "snapshot")
		if err != nil {
			t.Fatalf("api snapshot: %v\n%s", err, out)
		}
		var snap struct {
			Result struct {
				Snapshot struct {
					Layouts []struct {
						Panes []struct {
							PaneID string `json:"pane_id"`
							Rect   struct {
								Width  int `json:"width"`
								Height int `json:"height"`
							} `json:"rect"`
						} `json:"panes"`
					} `json:"layouts"`
				} `json:"snapshot"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(out), &snap) != nil {
			t.Fatalf("api snapshot answer %q", out)
		}
		for _, layout := range snap.Result.Snapshot.Layouts {
			for _, p := range layout.Panes {
				if p.PaneID == pane {
					return p.Rect.Width, p.Rect.Height
				}
			}
		}
		t.Fatalf("pane %s is not in the snapshot: %s", pane, out)
		return 0, 0
	}

	text := agyProofText()
	t.Logf("message length: %d characters", len(text))

	// The old path: one send-text of the whole message, which agy redraws for
	// every character it reads.
	pane, _ := openAgy("old")
	t0 := time.Now()
	if out, err := herdr("pane", "send-text", pane, text); err != nil {
		t.Fatalf("send-text: %v\n%s", err, out)
	}
	waitFor(t, "the old path to show the tail of the message", 120*time.Second, func() bool {
		return strings.Contains(screen(pane, "text"), "m_endmarker")
	})
	before := time.Since(t0)
	w, h := paneSize(pane)
	t.Logf("old path: the tail was visible after %.2f s", before.Seconds())
	writeAgyProof(t, w, h, "before-typed-text",
		"send a 2000 character message with pane send-text, the old path",
		"agy redraws for every character and the tail appears seconds later",
		fmt.Sprintf("message: %d characters\nsend-text: one call\ntail visible after: %.2f s", len(text), before.Seconds()),
		plain(screen(pane, "text")))

	// The new path: the same message as one bracketed paste. No Enter, so no
	// model turn starts; the chip shows what agy holds.
	pane, _ = openAgy("paste")
	t0 = time.Now()
	if out, err := herdr("pane", "send-text", pane, agyPasted(text)); err != nil {
		t.Fatalf("paste: %v\n%s", err, out)
	}
	waitFor(t, "agy to hold the message as one paste", 120*time.Second, func() bool {
		return strings.Contains(plain(screen(pane, "text")), "[Pasted text")
	})
	after := time.Since(t0)
	w, h = paneSize(pane)
	t.Logf("paste path: the paste chip appeared after %.2f s", after.Seconds())
	writeAgyProof(t, w, h, "after-paste",
		"send the same 2000 character message as one bracketed paste",
		"agy takes the whole message as one event and shows its paste chip",
		fmt.Sprintf("message: %d characters\nsend-text: one call\ntail visible after: %.2f s", len(text), after.Seconds()),
		plain(screen(pane, "text")))

	// The owner's draft. typeInPane must not type into the box and must give
	// the idle turn back, so the message waits for the next refresh.
	pane, pid := openAgy("draft")
	d := &Daemon{cfg: Config{HarnessPaths: map[string]string{"herdr": herdrBin}}}
	a := newAgyAdapter(d)
	start := agyProcessStart(pid)
	if start == "" {
		t.Fatal("no process start time for agy")
	}
	d.mu.Lock()
	d.agyEvents = map[string]antigravityEvent{}
	d.agyEvents["main"] = antigravityEvent{ConversationID: "main", Event: "Stop", FullyIdle: true, Started: true, PID: pid, ProcessStart: start}
	d.mu.Unlock()
	if out, err := herdr("pane", "send-text", pane, "owner's half-typed draft"); err != nil {
		t.Fatalf("owner draft: %v\n%s", err, out)
	}
	// agy redraws the box as it reads the text, so the whole draft is what
	// says the box is ready, not the first letter of it.
	waitFor(t, "the owner's draft in the box", 10*time.Second, func() bool {
		return agyInputHasDraft(screen(pane, "ansi")) && strings.Contains(plain(screen(pane, "text")), "owner's half-typed draft")
	})
	info := agyHerdrPane{bin: herdrBin, socket: socket, pane: pane}
	sent, uncertain, _ := a.typeInPane(antigravityInfo(pid), info, "agent-net must not join this draft", nil, false)
	if sent || uncertain {
		t.Fatalf("typed into the owner's draft: sent=%t uncertain=%t", sent, uncertain)
	}
	got := plain(screen(pane, "text"))
	if !strings.Contains(got, "owner's half-typed draft") || strings.Contains(got, "agent-net must not join") {
		t.Fatalf("the owner's draft changed:\n%s", got)
	}
	d.mu.Lock()
	held := d.agyEvents["main"].FullyIdle
	d.mu.Unlock()
	if !held {
		t.Fatal("the idle turn was not given back; the queued message could never be typed")
	}
	w, h = paneSize(pane)
	writeAgyProof(t, w, h, "draft-held",
		"type an owner draft, then offer agent-net a message with typeInPane",
		"agent-net types nothing, the draft is unchanged and the idle turn is kept",
		fmt.Sprintf("typeInPane: sent=%t uncertain=%t\nthe idle turn was kept: %t", sent, uncertain, held),
		got)

	// The owner clears the draft. No hook says so, so agent-net's scheduled
	// read of the pane is what finds the message typeable, and the gate it
	// waits on must open on the real screen: no draft, and an idle prompt.
	if out, err := herdr("pane", "send-keys", pane, "ctrl+u"); err != nil {
		t.Fatalf("clear the draft: %v\n%s", err, out)
	}
	waitFor(t, "the draft to leave the box", 10*time.Second, func() bool {
		return !agyInputHasDraft(screen(pane, "ansi"))
	})
	cleared := screen(pane, "ansi")
	if why := agyScreenHold(cleared, true); why != "" {
		t.Fatalf("the cleared box still holds a message: %s\n%s", why, plain(screen(pane, "text")))
	}
	w, h = paneSize(pane)
	writeAgyProof(t, w, h, "draft-cleared",
		"clear the owner's draft with ctrl+u and read the screen as the scheduled read does",
		"the box has no draft and an idle prompt, so the held message is typed next read",
		fmt.Sprintf("agyInputHasDraft: %t\nagyScreenHold: %q", agyInputHasDraft(cleared), agyScreenHold(cleared, true)),
		plain(screen(pane, "text")))
}

// antigravityInfo is the session typeInPane takes for the proof pane.
func antigravityInfo(pid int) protocol.SessionInfo {
	return protocol.SessionInfo{Harness: "agy", NativeID: "main", PID: pid}
}

// agyProofText is a message of about 2000 characters with the body first and
// the agent-net footer last, like the frame agent-net types into agy.
func agyProofText() string {
	const tail = `[agent-net] message m_endmarker from peer (claude, session s_proof). Answer with agent_message_reply (message_id="m_endmarker").`
	const line = "agent-net message body line with words that fill the width of an agy input box "
	var b strings.Builder
	for b.Len()+len(line)+1 < 2000-len(tail)-len("the last body line\n\n") {
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString("the last body line\n\n")
	b.WriteString(tail)
	return b.String()
}

// herdrSocketOf reads a named session's socket from herdr's session list.
func herdrSocketOf(t *testing.T, herdr func(...string) (string, error), name string) string {
	t.Helper()
	out, err := herdr("session", "list", "--json")
	if err != nil {
		t.Fatalf("session list: %v\n%s", err, out)
	}
	var r struct {
		Sessions []struct {
			Name   string `json:"name"`
			Socket string `json:"socket_path"`
		} `json:"sessions"`
	}
	if json.Unmarshal([]byte(out), &r) != nil {
		t.Fatalf("session list answer %q", out)
	}
	for _, s := range r.Sessions {
		if s.Name == name && filepath.IsAbs(s.Socket) {
			return s.Socket
		}
	}
	t.Fatalf("session %s has no socket: %s", name, out)
	return ""
}

// agyEmailRe hides the account line agy draws, which is the owner's address.
var agyEmailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

// writeAgyProof keeps one text frame for a reviewer.
func writeAgyProof(t *testing.T, w, h int, step, action, expected, facts, frame string) {
	t.Helper()
	dir := os.Getenv("AGENT_NET_PROOF_DIR")
	if dir == "" {
		return
	}
	capture := fmt.Sprintf("build: %s\nsize: %dx%d\nstep: %s\naction: %s\nexpected: %s\nerrors: none\n%s\n\n%s",
		os.Getenv("AGENT_NET_PROOF_BUILD"), w, h, step, action, expected, facts, frame)
	capture = agyEmailRe.ReplaceAllString(capture, "<account redacted>")
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("agy-type-%s.txt", step)), []byte(capture), 0o600); err != nil {
		t.Fatal(err)
	}
}
