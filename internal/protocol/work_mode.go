package protocol

import (
	"fmt"
	"strings"
)

// Work mode (decision 0098). It says who writes code in a session. It is a
// charter attribute, so it inherits global -> repo -> agent and the
// most specific level wins. Unset means on_request.
const (
	// AttrWorkMode is the charter attribute name; SettingWorkMode is the same
	// name as a node_settings_set setting.
	AttrWorkMode    = "work_mode"
	SettingWorkMode = "work_mode"
	// WorkModeOnRequest is the default: a session hands a task to a worker only
	// when the owner asks.
	WorkModeOnRequest = "on_request"
	// WorkModeWorkersCode is a default, not a ban: the session prefers agent-net
	// workers for code, and writes code itself when its lead or the owner asks,
	// or when doing it directly is plainly better.
	WorkModeWorkersCode = "workers_code"
)

// workModePrefix starts the work mode line of a charter text. The text is the
// one a session reads, so a reader that gets text only finds the line by it.
const workModePrefix = "Work mode"

// ValidateWorkMode checks a work mode value. An empty value clears the level.
func ValidateWorkMode(value string) error {
	switch value {
	case "", WorkModeOnRequest, WorkModeWorkersCode:
		return nil
	}
	return fmt.Errorf("work_mode must be %s or %s", WorkModeWorkersCode, WorkModeOnRequest)
}

// WorkModeSourceText names the level a work mode came from: "repo forge".
func WorkModeSourceText(src CharterSource) string {
	if src.Level == "global" || src.Scope == "" {
		return src.Level
	}
	return src.Level + " " + src.Scope
}

// WorkModeLine is the one line a session reads each turn when its effective
// work mode is not the default. It is empty for on_request and for an unset
// or invalid value, so a normal prompt costs no extra tokens. The same line
// reaches every harness: a turn, a Codex thread and an agy turn all read it.
func WorkModeLine(c Charter) string {
	if c.WorkMode != WorkModeWorkersCode {
		return ""
	}
	where := ""
	if c.Sources != nil {
		if list := (*c.Sources)["work_mode"]; len(list) > 0 {
			where = " (" + WorkModeSourceText(list[len(list)-1]) + ")"
		}
	}
	return workModePrefix + where + ": prefer workers for code. Write it yourself if your lead or owner asks or it is plainly better."
}

// WorkModeTextLine returns the work mode line inside a charter text, or "" when
// the text has none.
func WorkModeTextLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, workModePrefix+" ") || strings.HasPrefix(line, workModePrefix+" (") {
			return line
		}
	}
	return ""
}
