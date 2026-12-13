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
	// StandingOrdersHeading opens the owner's standing orders in the CTO's
	// start block (StandingOrdersBrief).
	StandingOrdersHeading = "The owner's standing orders."
	// HandoverNoteHeading opens the pointer to the latest handover note
	// (HandoverPointer).
	HandoverNoteHeading = "Latest handover note: "
)

// HandoverPointer points a new CTO conversation at the handover note a switch
// of harness left (decision 0171).
func HandoverPointer(name string) string {
	return HandoverNoteHeading + name + ". Read it with agent_notes_find, then its open asks, before anything else."
}

// StripStartBlock removes the start block from an owner message, leaving what
// the owner typed. The block is the charter text, then the lines the daemon
// adds after it (the notes index, the standing orders and the handover
// pointer), then the blank line that separates it from the text. A message
// without a block is returned unchanged.
func StripStartBlock(text string) string {
	if !hasStartBlockHeading(text) {
		return text
	}
	// The lines after the charter are one line each, or one line per order,
	// with no blank line among them. The block ends at the first blank line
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

// afterCharter are the headings of the lines the daemon puts after the charter.
var afterCharter = []string{NotesIndexHeading, StandingOrdersHeading, HandoverNoteHeading}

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
