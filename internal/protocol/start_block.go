package protocol

import "strings"

// The headings of the start block a session reads at start. context.get writes
// the charter under one of the charter headings. StripStartBlock also handles
// old transcripts that included a notes index.
const (
	AgentCharterHeading  = "[agent-net] Your agent charter:"
	CallerCharterHeading = "[agent-net] Caller agent charter:"
	GlobalCharterHeading = "[agent-net] Your effective charter, from agent-net"
	legacyNotesHeading   = "[agent-net] Your notes ("
)

// StripStartBlock removes the start block from an owner message, leaving what
// the owner typed. A blank line separates the charter from the message.
// A message without a block is returned unchanged.
func StripStartBlock(text string) string {
	if !hasStartBlockHeading(text) {
		return text
	}
	// The lines after the charter are one line each, with no blank line among
	// them. The block ends at the first blank line
	// after the first of them, so a blank line inside the charter cannot cut
	// the block short.
	if i := firstAfterCharter(text); i >= 0 {
		if j := strings.Index(text[i:], "\n\n"); j >= 0 {
			return text[i+j+2:]
		}
		return ""
	}
	if i := strings.Index(text, "\n\n"); i >= 0 {
		return text[i+2:]
	}
	return text
}

// afterCharter identifies the notes line in older transcripts.
var afterCharter = []string{legacyNotesHeading}

// firstAfterCharter is the index of the first line that opens a line after the
// charter, or -1 when there is none.
func firstAfterCharter(text string) int {
	first := -1
	for _, h := range afterCharter {
		i := -1
		if strings.HasPrefix(text, h) {
			i = 0
		} else if j := strings.Index(text, "\n"+h); j >= 0 {
			i = j + 1
		}
		if i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	return first
}

func hasStartBlockHeading(text string) bool {
	if strings.HasPrefix(text, AgentCharterHeading) || strings.HasPrefix(text, CallerCharterHeading) || strings.HasPrefix(text, GlobalCharterHeading) {
		return true
	}
	return firstAfterCharter(text) == 0
}
