package daemon

import (
	"context"
	"log"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A session Enter whose command failed in the TUI is written to the daemon
// log with the command's last output. The daemon never sees that command, and
// without the report the reason only existed on the owner's screen.
func TestEnterFailureIsLoggedWithTheCommandOutput(t *testing.T) {
	logs := &ctoLogBuffer{}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{logger: log.New(logs, "", 0)})
	cli := cliClient(t, n)

	cli.mustCall(protocol.OpEnterFailure, protocol.EnterFailure{
		SessionID: "s_stale",
		Name:      "garden", Harness: "codex", Argv: []string{"herdr", "--remote", "host-1"}, ExitCode: 7,
		Host: "mac-1",
		Err:  "exit status 1",
		Output: "herdr: server shut down: terminal attach failed: terminal term_6612 " +
			"already has an attached client\n\x1b[31mretry with --takeover\nevent=forged",
	})

	const want = `event=enter_failed session=s_stale err="exit status 1" host=mac-1 output="herdr: server shut down: terminal attach failed: terminal term_6612 already has an attached client [31mretry with --takeover event=forged"`
	eventually(t, "enter_failed line", func() bool { return strings.Contains(logs.String(), want) })
	if got := logs.String(); !strings.Contains(got, `name="garden" harness=codex argv=["herdr" "--remote" "host-1"] exit_code=7`) {
		t.Fatalf("missing command context: %q", got)
	}
	if strings.Contains(logs.String(), "\x1b") {
		t.Fatalf("a control character reached the log: %q", logs.String())
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.HasPrefix(line, "event=forged") {
			t.Fatalf("the output started a log line of its own: %q", logs.String())
		}
	}
}

// A session_enter that the daemon itself refuses is in the log too, so the
// lead sees the failures that never reach a command.
func TestFailedSessionEnterIsLogged(t *testing.T) {
	logs := &ctoLogBuffer{}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{logger: log.New(logs, "", 0)})

	if _, err := cliClient(t, n).call("session_enter", protocol.EnterRequest{SessionID: "s_nope"}); err == nil {
		t.Fatal("an unknown session was planned")
	}
	eventually(t, "enter_failed line", func() bool {
		return strings.Contains(logs.String(), `event=enter_failed session=s_nope err="`)
	})
}

func TestRefusedEnterPlanIsLogged(t *testing.T) {
	logs := &ctoLogBuffer{}
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "pi"}
	n := startNode(t, g, nodeOpts{adapter: fa, logger: log.New(logs, "", 0)})
	fa.setSessions(protocol.SessionInfo{Harness: "pi", NativeID: "test-session", PID: 1, Name: "test session", Status: "idle"})
	var id string
	eventually(t, "session id", func() bool {
		for _, s := range n.d.Sessions() {
			if s.SessionID != "" {
				id = s.SessionID
				return true
			}
		}
		return false
	})
	plan := enterOf(t, n, id, "")
	if len(plan.Argv) != 0 || plan.Note == "" {
		t.Fatalf("expected refusal: %+v", plan)
	}
	if !strings.Contains(logs.String(), plan.Note) {
		t.Fatalf("refusal not logged: %q", logs.String())
	}
}

// A refused Enter names the session in the log by its current agent-net name.
func TestRefusedEnterLogsTheCurrentName(t *testing.T) {
	logs := &ctoLogBuffer{}
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "pi"}
	n := startNode(t, g, nodeOpts{adapter: fa, logger: log.New(logs, "", 0)})
	fa.setSessions(protocol.SessionInfo{Harness: "pi", NativeID: "test-session", PID: 1, Name: "agent-net-v0.5.32-readiness", Status: "idle"})
	var id string
	eventually(t, "session id", func() bool {
		for _, s := range n.d.Sessions() {
			if s.SessionID != "" {
				id = s.SessionID
				return true
			}
		}
		return false
	})
	cliClient(t, n).mustCall(protocol.OpSessionRename, protocol.SessionRenameRequest{SessionID: id, Name: "agent-net lead"})
	eventually(t, "the current name", func() bool {
		v, err := n.d.agentView(context.Background(), id)
		return err == nil && v.Profile.Name == "agent-net lead"
	})
	if plan := enterOf(t, n, id, ""); len(plan.Argv) != 0 || plan.Note == "" {
		t.Fatalf("expected refusal: %+v", plan)
	}
	eventually(t, "enter_failed line", func() bool {
		return strings.Contains(logs.String(), `name="agent-net lead"`)
	})
	if strings.Contains(logs.String(), `name="agent-net-v0.5.32-readiness"`) {
		t.Fatalf("the log kept the old title: %q", logs.String())
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.HasPrefix(line, "event=enter_failed") {
			t.Logf("enter failure line: %s", line)
		}
	}
}

func TestEnterFailureMasksSecrets(t *testing.T) {
	logs := &ctoLogBuffer{}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{logger: log.New(logs, "", 0)})
	cliClient(t, n).mustCall(protocol.OpEnterFailure, protocol.EnterFailure{
		SessionID: "s_test", Err: "exit status 1", Output: "herdr: token=example-secret-value",
	})
	if got := logs.String(); strings.Contains(got, "example-secret-value") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("secret in log or missing mask: %q", got)
	}
}

func TestRemoteRefusedEnterLogsSessionDetails(t *testing.T) {
	logs := &ctoLogBuffer{}
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "pi"}
	remote := startNode(t, g, nodeOpts{adapter: fa})
	local := startNode(t, g, nodeOpts{logger: log.New(logs, "", 0)})
	fa.setSessions(protocol.SessionInfo{Harness: "pi", NativeID: "remote-test", PID: 1, Name: "remote garden", Status: "idle"})
	var id string
	eventually(t, "remote session", func() bool {
		for _, s := range remote.d.Sessions() {
			if s.NativeID == "remote-test" && s.SessionID != "" {
				id = s.SessionID
				return true
			}
		}
		return false
	})
	eventually(t, "remote session in directory", func() bool {
		view, err := local.d.agentView(t.Context(), id)
		return err == nil && view.Profile.Name == "remote garden"
	})
	plan := enterOf(t, local, id, "")
	if len(plan.Argv) != 0 || plan.Note == "" {
		t.Fatalf("expected refusal: %+v", plan)
	}
	got := logs.String()
	if !strings.Contains(got, `name="remote garden"`) || !strings.Contains(got, "harness=pi") || !strings.Contains(got, "host="+remote.d.hostName()) {
		t.Fatalf("missing remote session details: %q", got)
	}
}

func TestEnterFailureMasksArgvFlags(t *testing.T) {
	logs := &ctoLogBuffer{}
	d := &Daemon{log: log.New(logs, "", 0)}
	d.logEnterFailure(protocol.EnterFailure{SessionID: "s_test", Argv: []string{"herdr", "--token", "split-value", "--password=inline-value"}, ExitCode: 7})
	got := logs.String()
	if strings.Contains(got, "split-value") || strings.Contains(got, "inline-value") || strings.Count(got, "[REDACTED]") != 2 {
		t.Fatalf("argv secrets not masked: %q", got)
	}
}

func TestEnterFailureLogsExitCodeWithoutArgv(t *testing.T) {
	logs := &ctoLogBuffer{}
	d := &Daemon{log: log.New(logs, "", 0)}
	d.logEnterFailure(protocol.EnterFailure{SessionID: "s_test", Argv: []string{}, ExitCode: 7})
	if got := logs.String(); !strings.Contains(got, "exit_code=7") || strings.Contains(got, "argv=") {
		t.Fatalf("missing exit code or unexpected argv: %q", got)
	}
}

func TestEnterFailureKeepsTextWithinProtocolLimit(t *testing.T) {
	logs := &ctoLogBuffer{}
	d := &Daemon{log: log.New(logs, "", 0)}
	reason := strings.Repeat("x", 700)
	d.logEnterFailure(protocol.EnterFailure{SessionID: "s_test", Output: reason})
	if !strings.Contains(logs.String(), reason) {
		t.Fatalf("failure text was cut before protocol limit: %q", logs.String())
	}
}
