package protocol

import (
	"fmt"
	"regexp"
	"strings"
)

// claudeAliases are the loose names Claude Code takes after --model. Each one
// stands for the newest id of its family, so a worker that asks for "sonnet"
// runs claude-sonnet-5-6. Claude Code has no list command, so this table and
// the claude-<family>-<version> shape are the whole check.
var claudeAliases = map[string]string{
	"fable":  "claude-fable-5",
	"haiku":  "claude-haiku-5-5",
	"opus":   "claude-opus-5-6",
	"sonnet": "claude-sonnet-5-6",
}

// claudeModelShape matches a full Claude id: claude-<family>-<major>, with an
// optional minor version and an optional snapshot date (claude-haiku-4-5-20251001).
var claudeModelShape = regexp.MustCompile(`^claude-[a-z]+-[0-9]+(-[0-9]{1,2})?(-[0-9]{8})?$`)

// ResolveClaudeModel checks a model name for a Claude worker or profile. An
// alias becomes its newest id. A full id of the right shape is kept as written,
// even one this build has never seen: Claude Code refuses an id it does not
// know when it starts. Any other name is refused. A trailing effort is kept.
func ResolveClaudeModel(query string) (string, error) {
	query = strings.TrimSpace(query)
	base, level := SplitModelLevel(query)
	base = strings.ToLower(base)
	if full, ok := claudeAliases[base]; ok {
		base = full
	}
	if !claudeModelShape.MatchString(base) {
		return "", fmt.Errorf("%q is not a Claude model id: write the full id, such as claude-sonnet-5-6, or one of the aliases opus, sonnet, haiku, fable", query)
	}
	return modelWithLevel(base, level), nil
}
