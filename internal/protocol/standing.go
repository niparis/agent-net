package protocol

import (
	"errors"
	"regexp"
	"strings"
)

// OpFolderTrust trusts a folder for Claude Code on a machine, or removes the
// trust agent-net added. The owner at the keyboard and the CTO (on the owner's
// instruction) use it. It takes FolderTrustRequest and answers FolderTrustResult.
const OpFolderTrust = "folder_trust"

// Frames that carry a folder trust to the machine that holds the folder.
// The gateway checks the owner session and asks that machine, as it does for
// a session start. The target checks the owner flag again.
const (
	FrameSessionTrustFolder      = "session.trust_folder"
	FrameSessionOwnerTrustFolder = "session.owner_trust_folder"
)

// FolderTrustRequest names the folder by a registered Project or by an absolute
// or ~ Path, on the machine NodeID (empty means this machine). Remove takes the
// trust away again; it is the undo of a trust that agent-net added.
type FolderTrustRequest struct {
	Project string `json:"project,omitempty"`
	Path    string `json:"path,omitempty"`
	NodeID  string `json:"node_id,omitempty"`
	Remove  bool   `json:"remove,omitempty"`
}

// FolderTrustResult answers OpFolderTrust. Added is true only when the folder
// was not trusted before, so only then is the undo offered.
type FolderTrustResult struct {
	Path     string `json:"path"`
	NodeID   string `json:"node_id,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Project  string `json:"project,omitempty"`
	Trusted  bool   `json:"trusted"`
	Added    bool   `json:"added,omitempty"`
}

// SessionFolderTrustRelay is the owner's folder trust sent to another machine.
type SessionFolderTrustRelay struct {
	Owner  string `json:"owner_session"`
	NodeID string `json:"node_id"`
	FolderTrustRequest
}

// SessionOwnerFolderTrust is the gateway's frame to the machine that holds the
// folder. FromNode is the machine the owner session belongs to.
type SessionOwnerFolderTrust struct {
	Owner    string `json:"owner_session"`
	FromNode string `json:"from_node"`
	FolderTrustRequest
}

// The standing_orders table holds the gateway notes (decision 0158). The
// owner's orders and rules left it for charters. The op below lists notes,
// removes one and puts one back, for the TUI's notes section.
const (
	OpStandingOrders = "standing_orders" // takes StandingOrdersRequest, answers StandingOrdersResult

	StandingSourceOwner = "owner"
	StandingSourceCTO   = "cto"

	StandingActionList   = "list"
	StandingActionRemove = "remove"
)

// StandingOrder is one row of the table: a gateway note. Source says who
// wrote it.
type StandingOrder struct {
	Tags      []string `json:"tags,omitempty"`
	Pinned    bool     `json:"pinned,omitempty"`
	UpdatedAt int64    `json:"updated_at,omitempty"`
	Snippet   string   `json:"snippet,omitempty"`
	ID        string   `json:"id"`
	Text      string   `json:"text"`
	SavedAt   int64    `json:"saved_at"`
	Source    string   `json:"source"`
	Kind      string   `json:"kind,omitempty"`
	Area      string   `json:"area,omitempty"`
	Ref       string   `json:"ref,omitempty"`
	// A gateway note (decision 0158) also has a scope, the agent or project it
	// belongs to, a name and a one-line description. Uses and UsedAt say how
	// often and when it was last read or written. Stale is true when nobody did
	// for 30 days.
	Scope       string `json:"scope,omitempty"`
	ScopeRef    string `json:"scope_ref,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	UsedAt      int64  `json:"used_at,omitempty"`
	Uses        int    `json:"uses,omitempty"`
	Stale       bool   `json:"stale,omitempty"`
}

// StandingOrdersRequest is OpStandingOrders and the gateway frames
// standing.save, standing.list and standing.remove. Restore puts a removed
// note back with its old ID, time and source (the undo of a removal).
type StandingOrdersRequest struct {
	Action  string         `json:"action,omitempty"`
	ID      string         `json:"order_id,omitempty"`
	Restore *StandingOrder `json:"restore,omitempty"`
}

// StandingOrdersResult returns the notes after a call, and the note a remove
// deleted.
type StandingOrdersResult struct {
	// Notes are the gateway notes (decision 0158), newest first.
	Notes []StandingOrder `json:"notes,omitempty"`
	Order *StandingOrder  `json:"order,omitempty"`
}

// CleanStandingText trims a note body and checks it is not empty.
func CleanStandingText(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("a note needs text")
	}
	return text, nil
}

var askIDPattern = regexp.MustCompile(`\b[a-z]{1,4}_[0-9a-f]{4,}\b|\b[0-9a-f]{7,}\b`)

// NormalizeAskText folds case and whitespace and removes IDs for deduplication.
func NormalizeAskText(s string) string {
	s = strings.ToLower(s)
	s = askIDPattern.ReplaceAllString(s, "")
	return strings.Join(strings.Fields(s), " ")
}
