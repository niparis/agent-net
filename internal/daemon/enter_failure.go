package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// A session Enter is planned by the daemon and run by the TUI in the owner's
// terminal. When the command ends with an error, only the TUI knows why. These
// two paths put it in the daemon log: the plan's own error, and a report from
// the TUI with the command's last output. The lead reads them with
// agent_machine_log.

func redactEnterText(text string, env map[string]string) string {
	values := []string{os.Getenv("AGENT_NET_CODEX_TOKEN"), os.Getenv("OPENCODE_SERVER_PASSWORD")}
	for _, value := range env {
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		if value != "" {
			text = strings.ReplaceAll(text, value, redact.Mask)
		}
	}
	return redact.Secrets(text)
}

// logEnterFailure writes one line for a session Enter that failed.
func (d *Daemon) logEnterFailure(e protocol.EnterFailure) {
	if d.log == nil {
		return
	}
	safe := func(s string) string { return logText(redactEnterText(s, nil), 400) }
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
	if e.Argv != nil {
		args := make([]string, len(e.Argv))
		for i, arg := range e.Argv {
			args[i] = safe(arg)
		}
		line += fmt.Sprintf(" argv=%q exit_code=%d", args, e.ExitCode)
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
