package protocol

import "time"

// The owner's words count wherever he typed them. A start's owner_words quote
// is found first in the caller's own session, then in any session he typed in
// on the caller's machine, and then in the gateway's store of what he typed on
// every machine. Only text he typed himself is kept: pasted blocks, injected
// turns and scheduled prompts are dropped before the words leave the machine.
// A message the owner sent in person counts too, for every session.

// OwnerWordsWindow is how long a prompt the owner typed, or an in-person
// message he sent, counts as his words.
const OwnerWordsWindow = 24 * time.Hour

const MessageOwnerWordsNotFound = "the owner did not type that in this session in the last 24 hours"

// FrameMessageSendOwnerWords makes an older gateway refuse rather than ignore
// the owner_words field of a send.
const FrameMessageSendOwnerWords = "msg.send_owner_words"

// MaxOwnerWordsPerSession and MaxOwnerWordsBytes bound the memory one session's
// words can take, on a machine and at the gateway: 8 MB at the worst.
const (
	MaxOwnerWordsPerSession = 500
	MaxOwnerWordsBytes      = 16 * 1024
)

// OwnerWordsSourceMessage names words found in a message the owner sent in
// person. An empty source is a prompt he typed or an answer he gave.
const OwnerWordsSourceMessage = "message"

// Frames of the gateway's store of the owner's words.
const (
	// FrameOwnerWordsKeep is machine to gateway: keep a prompt the owner
	// typed in a session of that machine. Params OwnerWordsKeep.
	FrameOwnerWordsKeep = "owner.words_keep"
	// FrameOwnerWordsFind is machine to gateway: find a quote in what the
	// owner typed in any session in the last OwnerWordsWindow. Params
	// OwnerWordsFind, answer OwnerWordsFound.
	FrameOwnerWordsFind = "owner.words_find"
)

// MethodOwnerWordsFind is the daemon method behind agent_owner_words_find: a
// session asks whether the owner typed a quote. Params OwnerWordsCheckArgs,
// answer OwnerWordsCheck. It reads and changes nothing.
const MethodOwnerWordsFind = "owner_words_find"

// OwnerWordsCheckArgs is the input of agent_owner_words_find.
type OwnerWordsCheckArgs struct {
	Quote string `json:"quote"`
}

// OwnerWordsCheck is the answer of agent_owner_words_find. It says where and
// when the owner typed the quote. It never carries his text. Source is
// "typed" for a prompt he typed in that session, and "message" for an
// in-person message he sent to it. Every field is empty when the quote is not
// found.
type OwnerWordsCheck struct {
	Found       bool   `json:"found"`
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	At          string `json:"at"`
	Source      string `json:"source"`
}

// OwnerWordsKeep is FrameOwnerWordsKeep. At is the time he typed it, in Unix
// nanoseconds. Exact marks a text a quote must match whole (OwnerRecordMatch).
type OwnerWordsKeep struct {
	Session string `json:"session_id"`
	Text    string `json:"text"`
	At      int64  `json:"at"`
	Exact   bool   `json:"exact,omitempty"`
}

// OwnerWordsFind is FrameOwnerWordsFind. Caller is the session that asks; the
// gateway looks in every session's prompts and messages whoever asks.
type OwnerWordsFind struct {
	Quote  string `json:"quote"`
	Caller string `json:"caller,omitempty"`
}

// OwnerWordsFound is the answer to FrameOwnerWordsFind: the session of the
// latest prompt that holds the quote and when he typed it, in Unix nanoseconds.
// For OwnerWordsSourceMessage the session is the one the owner sent it to.
type OwnerWordsFound struct {
	Found   bool   `json:"found"`
	Session string `json:"session_id,omitempty"`
	At      int64  `json:"at,omitempty"`
	Source  string `json:"source,omitempty"`
}

// OwnerWordsReceipt is the line a start that went ahead on the owner's words
// gives its caller and its notice.
func OwnerWordsReceipt(session string, at time.Time) string {
	session = NeutralizeMarkers(oneLine(session, 80))
	if session == "" {
		session = "unknown"
	}
	return "owner_words found in what the owner typed in " + session + " at about " + at.UTC().Format("2006-01-02 15:04 UTC") + "."
}

// OwnerWordsMessageReceipt is the line for a quote found in a message the
// owner sent in person.
func OwnerWordsMessageReceipt(session string, at time.Time) string {
	session = NeutralizeMarkers(oneLine(session, 80))
	if session == "" {
		session = "unknown"
	}
	return "owner_words found in a message the owner sent to " + session + " at about " + at.UTC().Format("2006-01-02 15:04 UTC") + "."
}
