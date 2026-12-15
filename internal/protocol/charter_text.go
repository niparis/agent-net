package protocol

import (
	"fmt"
	"strings"
)

// FrameCharterChanged is the frame the gateway sends to every connected daemon
// after the owner or the CTO changes a charter value (any level). A
// daemon drops what it cached of charter text, so the next turn of every
// session reads the new value without a timer running out first.
const FrameCharterChanged = "charter.changed"

// MethodCharterText is the local method with which an MCP server asks, once at
// start, for the charter text that goes into its instructions.
const MethodCharterText = "charter_text"

// CharterTextResult answers MethodCharterText. Text is the charter context of
// the bound session (its node and its agent). It is empty when there is nothing to say.
type CharterTextResult struct {
	Text string `json:"text,omitempty"`
}

// MaxInstructionsRunes is how long the MCP server instructions may be. Claude
// Code caps the length of MCP server text (about 2 KB unless the owner raises
// CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH), so the text stays under that and the
// cut falls where this code chooses.
const MaxInstructionsRunes = 2000

const instructionsCut = "\n(cut here to fit the client's limit; your charter on every turn has the rest)"

// InstructionsWith adds the charter text to the fixed MCP instructions. The
// fixed text always comes first and whole; the charter is cut at a line end if
// the total would pass MaxInstructionsRunes. With no charter it returns base.
func InstructionsWith(charter, base string) string {
	charter = strings.TrimSpace(charter)
	if charter == "" {
		return base
	}
	out := base + "\n\n" + charter
	if len([]rune(out)) <= MaxInstructionsRunes {
		return out
	}
	room := MaxInstructionsRunes - len([]rune(base+"\n\n")) - len([]rune(instructionsCut))
	if room <= 0 {
		return base
	}
	cut := []rune(charter)[:room]
	if i := strings.LastIndex(string(cut), "\n"); i > 0 {
		cut = []rune(string(cut)[:i])
	}
	return fmt.Sprintf("%s\n\n%s%s", base, string(cut), instructionsCut)
}
