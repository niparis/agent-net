package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// suspendStandIn behaves like agy at the terminal: it reads raw bytes, and on
// ctrl+z it stops its own process group. $1 collects the bytes of a message;
// Enter ends one.
const suspendStandIn = `#!/bin/sh
echo $$ > "$1.pid"
stty raw -echo
printf 'READY\r\n'
while dd bs=1 count=1 of="$1.byte" 2>/dev/null; do
  case "$(od -An -tx1 "$1.byte" | tr -d ' \n')" in
    1a) stty sane; printf 'SUSPENDING\n'; kill -TSTP 0; stty raw -echo; printf 'BACK\r\n' ;;
    0d) printf 'RECEIVED\r\n' ;;
    *) cat "$1.byte" >> "$1" ;;
  esac
done
`

// TestHerdrSuspendRealPane runs a real herdr, in a temporary config folder of
// its own, with bash as the pane's login shell. It shows that ctrl+z in an
// agent-net view does not leave the program stopped, that non-ASCII text
// arrives byte for byte, and that nothing is typed into a pane whose shell has
// the terminal. With AGENT_NET_AGY_BIN it also presses ctrl+z on the real agy.
// scripts/herdr-suspend-proof.sh runs it and keeps the frames.
func TestHerdrSuspendRealPane(t *testing.T) {
	bin := os.Getenv("AGENT_NET_HERDR_BIN")
	if !filepath.IsAbs(bin) || !isExecutable(bin) {
		t.Skip("set AGENT_NET_HERDR_BIN to a herdr binary to run against a real herdr (scripts/herdr-suspend-proof.sh)")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	// Socket paths must stay short, so not under t.TempDir.
	root, err := os.MkdirTemp("", "hsp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, k := range []string{"HERDR_CONFIG_PATH", "HERDR_SESSION", "HERDR_SOCKET_PATH", "HERDR_ENV", "HERDR_PANE_ID", "HERDR_TAB_ID", "HERDR_WORKSPACE_ID", "HERDR_BIN_PATH"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("AGENT_NET_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("SHELL", bash)
	t.Setenv("PS1", "$ ")
	if err := os.MkdirAll(os.Getenv("HOME"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeHerdrStateFile(filepath.Join(root, "xdg", "herdr", "config.toml"), []byte("onboarding = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := setProcessEnviron(osProcessEnviron)
	t.Cleanup(func() { setProcessEnviron(orig) })

	d := &Daemon{cfg: Config{HarnessPaths: map[string]string{"herdr": bin}}, agyEvents: map[string]antigravityEvent{}}
	a := &agyAdapter{d: d}
	t.Cleanup(func() {
		stop := exec.Command(bin, "--session", agentNetHerdrSession, "server", "stop")
		stop.Env = herdrCleanEnv()
		_ = stop.Run()
	})
	harness := filepath.Join(root, "agy")
	writeExecutable(t, harness, suspendStandIn)

	var socket string
	screen := func(pane string) string {
		out, _ := d.herdrRun(bin, socket, "pane", "read", pane, "--source", "recent", "--lines", "60")
		return string(out)
	}
	shows := func(pane, want string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !strings.Contains(screen(pane), want) {
			if time.Now().After(deadline) {
				t.Fatalf("pane %s never showed %q:\n%s", pane, want, screen(pane))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	key := func(pane, name string) {
		t.Helper()
		if _, err := d.herdrRun(bin, socket, "pane", "send-keys", pane, name); err != nil {
			t.Fatal(err)
		}
	}
	frame := func(step, action, expected, pane, note string) {
		t.Helper()
		dir := os.Getenv("AGENT_NET_PROOF_DIR")
		if dir == "" {
			return
		}
		body := fmt.Sprintf("build: %s\nsize: herdr headless pane, 24 rows\nstep: %s\naction: %s\nexpected: %s\nerrors: none\n%s\n%s",
			os.Getenv("AGENT_NET_PROOF_BUILD"), step, action, expected, note, screen(pane))
		if err := os.WriteFile(filepath.Join(dir, "herdr-suspend-"+step+".txt"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	session := func(out string) protocol.SessionInfo {
		t.Helper()
		var pid int
		waitFor(t, "the stand-in's pid", 10*time.Second, func() bool {
			raw, _ := os.ReadFile(out + ".pid")
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			return pid > 1
		})
		return protocol.SessionInfo{PID: pid, NativeID: filepath.Base(out)}
	}
	found := func(info protocol.SessionInfo) bool {
		_, hold := a.agentNetPane(info)
		return hold.why == ""
	}

	// A view as agent-net opens it.
	out := filepath.Join(root, "view")
	opened := d.openInHerdr("proof", "garden", protocol.EnterPlan{Argv: []string{harness, out}})
	if !opened.OpenedHerdr {
		t.Fatalf("plan %+v", opened)
	}
	pane := opened.HerdrPane
	socket = d.hostedSocket("proof")
	shows(pane, "READY")
	info := session(out)
	waitFor(t, "the stand-in in the foreground", 10*time.Second, func() bool { return found(info) })

	key(pane, "ctrl+z")
	shows(pane, "BACK")
	if !found(info) {
		t.Fatalf("not in the foreground after ctrl+z:\n%s", screen(pane))
	}
	if p, _, ok := d.findHerdrView(bin, socket, herdrViewID("proof")); !ok || p != pane {
		t.Fatalf("the view is not found again: %q %v", p, ok)
	}
	frame("ctrl-z-in-view", "send ctrl+z to the view", "the program stops itself and is resumed; the view is still found", pane, "")

	text := "[\u200bagent-net] h\u00e9llo \u2014 \u6f22\u5b57 \U0001f389 e\u0301 \u00a0 ~^z\nsecond line"
	start := agyProcessStart(info.PID)
	d.agyEvents[info.NativeID] = antigravityEvent{Event: "Stop", FullyIdle: true, PID: info.PID, ProcessStart: start}
	target, _ := a.agentNetPane(info)
	if sent, uncertain, _ := a.typeInPane(info, target, text, nil, false); !sent || uncertain {
		t.Fatalf("typeInPane: sent=%v uncertain=%v", sent, uncertain)
	}
	shows(pane, "RECEIVED")
	got, err := os.ReadFile(out)
	if err != nil || string(got) != agyPasted(text) {
		t.Fatalf("received %q, sent %q: %v", got, agyPasted(text), err)
	}
	frame("non-ascii-byte-for-byte", "type a message with a zero-width space and other non-ASCII text", "the program reads the bytes that were sent",
		pane, fmt.Sprintf("sent     %x\nreceived %x\n", agyPasted(text), got))

	// A program started by hand in the pane's shell, which job control can
	// stop: the pane then belongs to the shell.
	created, err := d.herdrRun(bin, socket, "workspace", "create", "--label", "by-hand")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(created), `"pane_id":"`)
	byHand, _, _ := strings.Cut(rest, `"`)
	out = filepath.Join(root, "byhand")
	if _, err := d.herdrRun(bin, socket, "pane", "run", byHand, harness+" "+out); err != nil {
		t.Fatal(err)
	}
	shows(byHand, "READY")
	info = session(out)
	waitFor(t, "the stand-in in the foreground", 10*time.Second, func() bool { return found(info) })
	key(byHand, "ctrl+z")
	shows(byHand, "Stopped")
	if sent, uncertain, _ := a.typeInHerdr(info, protocol.Message{ID: "m_held", Body: "must not reach the shell"}); sent || uncertain {
		t.Fatalf("typed into the shell: sent=%v uncertain=%v", sent, uncertain)
	}
	if strings.Contains(screen(byHand), "must not reach") {
		t.Fatalf("the text is on the shell's screen:\n%s", screen(byHand))
	}
	frame("held-while-suspended", "suspend a program started by hand, then deliver a message", "the shell has the pane and nothing is typed", byHand, "")
	if _, err := d.herdrRun(bin, socket, "pane", "run", byHand, "fg"); err != nil {
		t.Fatal(err)
	}
	shows(byHand, "BACK")
	waitFor(t, "the stand-in in the foreground after fg", 10*time.Second, func() bool { return found(info) })
	frame("found-after-fg", "type fg", "the program has the pane again and can be typed into", byHand, "")

	agy := os.Getenv("AGENT_NET_AGY_BIN")
	if agy == "" {
		return
	}
	// Not signed in, agy shows its login menu; no model is called.
	real := d.openInHerdr("agy-proof", "agy", protocol.EnterPlan{Argv: []string{agy}})
	if !real.OpenedHerdr {
		t.Fatalf("plan %+v", real)
	}
	shows(real.HerdrPane, "> 1.")
	key(real.HerdrPane, "ctrl+z")
	key(real.HerdrPane, "down")
	shows(real.HerdrPane, "> 2.")
	key(real.HerdrPane, "ctrl+z")
	key(real.HerdrPane, "up")
	waitFor(t, "agy to answer after the second ctrl+z", 20*time.Second, func() bool {
		out, _ := d.herdrRun(bin, socket, "pane", "read", real.HerdrPane, "--source", "visible")
		return strings.Contains(string(out), "> 1.")
	})
	frame("real-agy", "on the real agy: ctrl+z, down, ctrl+z, up", "agy keeps drawing and follows the arrows", real.HerdrPane, "")
}
