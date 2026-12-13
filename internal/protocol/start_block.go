package protocol

import "strings"

// The headings of the start block a session reads at start. context.get writes
// the charter under one of the charter headings and, when the session has notes,
// a notes index line after it. The daemon hides that block in the CTO timeline
// with StripStartBlock, so these headings and the text it strips stay in step.
const (
	AgentCharterHeading  = "[agent-net] Your agent charter:"
	CallerCharterHeading = "[agent-net] Caller agent charter:"
	GlobalCharterHeading = "[agent-net] Your effective charter, from agent-net"
	NotesIndexHeading    = "[agent-net] Your notes ("
)

// StripStartBlock removes the start block from an owner message, leaving what
// the owner typed. The block is the charter text, the notes index line when the
// session has notes, and the blank line that separates it from the text. A
// message without a block is returned unchanged.
func StripStartBlock(text string) string {
	if !hasStartBlockHeading(text) {
		return text
	}
	// The notes line is the last line of the block. Find its end before the
	// blank separator, so a blank line inside a charter value does not cut the
	// block short.
	if i := strings.Index(text, "\n"+NotesIndexHeading); i >= 0 {
		if j := strings.Index(text[i+1:], "\n\n"); j >= 0 {
			return text[i+1+j+2:]
		}
		return ""
	}
	if i := strings.Index(text, "\n\n"); i >= 0 {
		return text[i+2:]
	}
	return text
}

func hasStartBlockHeading(text string) bool {
	return strings.HasPrefix(text, AgentCharterHeading) ||
		strings.HasPrefix(text, CallerCharterHeading) ||
		strings.HasPrefix(text, GlobalCharterHeading)
}
