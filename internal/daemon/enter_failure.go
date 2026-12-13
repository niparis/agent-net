package daemon

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// A session Enter is planned by the daemon and run by the TUI in the owner's
// terminal. When the command ends with an error, only the TUI knows why. These
// two paths put it in the daemon log: the plan's own error, and a report from
// the TUI with the command's last output. The lead reads them with
// agent_machine_log.

// logEnterFailure writes one line for a session Enter that failed.
func (d *Daemon) logEnterFailure(e protocol.EnterFailure) {
	if d.log == nil {
		return
	}
	safe := func(s string) string { return logText(redact.SecretsWithEnv(s, nil), protocol.EnterFailureMaxText) }
	line := fmt.Sprintf("event=enter_failed session=%s err=%q",
		logToken(safe(e.SessionID)), safe(e.Err))
	if e.Host != "" {
		line += " host=" + logToken(safe(e.Host))
	}
	if e.Output != "" {
		line += fmt.Sprintf(" output=%q", safe(e.Output))
	}
	if e.Name != "" {
		line += fmt.Sprintf(" name=%q", safe(e.Name))
	}
	if e.Harness != "" {
		line += " harness=" + logToken(safe(e.Harness))
	}
	if len(e.Argv) > 0 {
		args := redact.ArgvWithEnv(e.Argv, nil)
		for i, arg := range args {
			args[i] = logText(arg, protocol.EnterFailureMaxText)
		}
		line += fmt.Sprintf(" argv=%q", args)
	}
	if e.ExitCode != 0 {
		line += fmt.Sprintf(" exit_code=%d", e.ExitCode)
	}
	d.log.Printf("%s", line)
}

// enterFailure takes a report from the TUI: a session Enter it ran failed.
func (lc *localConn) enterFailure(client string, raw json.RawMessage) (any, error) {
	if client != "cli" {
		return nil, errors.New("enter_failure needs a cli client")
	}
	var e protocol.EnterFailure
	if json.Unmarshal(raw, &e) != nil || e.SessionID == "" {
		return nil, errors.New("bad enter_failure params")
	}
	lc.d.logEnterFailure(e)
	return map[string]bool{"ok": true}, nil
}
