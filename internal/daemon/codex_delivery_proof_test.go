package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// TestCodexDeliveryScreenProof opens the real Codex terminal on a temporary
// thread. The delivery regression itself is covered by the fake shared server.
func TestCodexDeliveryScreenProof(t *testing.T) {
	tmux := os.Getenv("AGENT_NET_TMUX_BIN")
	if !filepath.IsAbs(tmux) || !isExecutable(tmux) {
		t.Skip("tmux is required to capture the Codex terminal")
	}
	n, _, codexHome, _, repo := realCodexFirstMessageNode(t)
	t.Setenv("SHELL", "/bin/sh")
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME"} {
		t.Setenv(name, filepath.Join(codexHome, name))
	}
	const message = "Please check the build once."
	r, err := n.d.sessionStart(context.Background(), protocol.SessionStartRequest{
		Project: repo, Harness: "codex", NodeID: "Codex-Probe", CTOProposal: true, FirstMessage: message,
	})
	if err != nil || r.Status != "started" {
		t.Fatalf("start: %+v %v", r, err)
	}
	waitCodexRollout(t, codexHome, r.NativeID, func(answers []string, text string) bool {
		return strings.Contains(text, message) && len(answers) > 0
	})
	socket := filepath.Join(shortDir(t), "tmux.sock")
	tm := func(args ...string) string {
		out, err := exec.Command(tmux, append([]string{"-f", "/dev/null", "-S", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	t.Cleanup(func() { exec.Command(tmux, "-S", socket, "kill-server").Run() })
	bin := os.Getenv("AGENT_NET_REAL_CODEX_BIN")
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		name := fmt.Sprintf("codex-%d", size[0])
		cmd := "env HOME=" + shellQuote(codexHome) + " CODEX_HOME=" + shellQuote(codexHome) + " TERM=xterm-256color LC_ALL=C TZ=UTC " + shellQuote(bin) + " resume --remote unix:// " + shellQuote(r.NativeID)
		tm("new-session", "-d", "-x", fmt.Sprint(size[0]), "-y", fmt.Sprint(size[1]), "-s", name, "/bin/sh")
		tm("set-option", "-t", name, "remain-on-exit", "on")
		tm("send-keys", "-t", name, "-l", cmd)
		tm("send-keys", "-t", name, "Enter")
		var frame string
		waitFor(t, "the delivered message on the Codex screen", 30*time.Second, func() bool {
			frame = tm("capture-pane", "-p", "-t", name)
			return strings.Contains(frame, message)
		})
		if strings.Count(frame, message) != 1 {
			t.Fatalf("%dx%d: expected one visible message:\n%s", size[0], size[1], frame)
		}
		t.Logf("build: %s\nstep open: open the Codex thread at %dx%d after delivery\nerrors: none\n%s", os.Getenv("AGENT_NET_PROOF_BUILD"), size[0], size[1], frame)
		tm("kill-session", "-t", name)
	}
}
