package protocol

import (
	"fmt"
	"strings"
	"unicode"
)

// CharterValueMaxBytes is the maximum UTF-8 byte length of a charter value.
const CharterValueMaxBytes = 2048

// CharterAttributes are the charter fields an owner may set, in edit order.
// Consumers, Needs and Notes are deprecated and stay read-only.
var CharterAttributes = []string{"purpose", "maturity", "accepts", "refuses", "feature_requests", "escalate", "maturity_note", "rules"}

// ValidCharterAttribute reports whether name is one of CharterAttributes.
func ValidCharterAttribute(name string) bool {
	for _, attr := range CharterAttributes {
		if attr == name {
			return true
		}
	}
	return false
}

// CharterSource identifies one effective field contribution.
type CharterSource struct {
	Level string `json:"level"`
	Scope string `json:"scope,omitempty"`
	Value string `json:"value"`
}
type CharterSources map[string][]CharterSource

// NodePlace is where one record sits in the tree (decision 0205): its Repo and
// the leads above it. The gateway builds it from the same data as the turn
// text, so the card and the turn text agree.
type NodePlace struct {
	Repo      string `json:"repo,omitempty"`
	RepoLead  string `json:"repo_lead,omitempty"`
	ReportsTo string `json:"reports_to,omitempty"`
}

// Charter contains the fixed, independently versioned attributes of a node.
// Deprecated Consumers, Needs and Notes stay empty for older readers.
type Charter struct {
	MaturityNote    string          `json:"maturity_note,omitempty"`
	Rules           string          `json:"rules,omitempty"`
	Sources         *CharterSources `json:"sources,omitempty"`
	Purpose         string          `json:"purpose,omitempty"`
	Maturity        string          `json:"maturity,omitempty"`
	Accepts         string          `json:"accepts,omitempty"`
	Refuses         string          `json:"refuses,omitempty"`
	FeatureRequests string          `json:"feature_requests,omitempty"`
	Consumers       string          `json:"consumers,omitempty"`
	Escalate        string          `json:"escalate,omitempty"`
	Needs           string          `json:"needs,omitempty"`
	Notes           string          `json:"notes,omitempty"`
}

type GraphLocation struct {
	Machine string `json:"machine"`
	Path    string `json:"path"`
}

type GraphSession struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Machine   string `json:"machine"`
	Status    string `json:"status"`
	Online    bool   `json:"online"`
	StartedBy string `json:"started_by,omitempty"`
}

// NodeBot is what the Graph shows of a connected bot app on its agent node.
// ConnectedAt and LastUsedAt are Unix nanoseconds; LastUsedAt is 0 when the
// bot never called. CanCall lists the shared MCP servers the owner granted.
type NodeBot struct {
	Client      string   `json:"client,omitempty"`
	ConnectedAt int64    `json:"connected_at,omitempty"`
	LastUsedAt  int64    `json:"last_used_at,omitempty"`
	CanCall     []string `json:"can_call,omitempty"`
	// Parent is the app node ID on the node of a name the bot acts under
	// (decision 0118). It is empty on the app's own node.
	Parent string `json:"parent,omitempty"`
}

// Node is a component, an agent or the CTO. Components can be implicit projects.
type Node struct {
	Active     *bool     `json:"active,omitempty"`
	Ref        *GraphRef `json:"ref,omitempty"`
	Owner      *GraphRef `json:"owner,omitempty"`
	Lead       *GraphRef `json:"lead,omitempty"`
	AgentCount int       `json:"agent_count,omitempty"`
	Role       string    `json:"role,omitempty"`
	// Bot is set on the agent node of a connected bot app (role "bot").
	Bot *NodeBot `json:"bot,omitempty"`
	// Place is the record's position in the authority tree, built by the
	// gateway from the same data as the turn text (decision 0089).
	Place     *NodePlace `json:"place,omitempty"`
	Name      string     `json:"name"`
	Kind      string     `json:"kind"`
	CreatedAt int64      `json:"created_at,omitempty"`
	Charter   Charter    `json:"charter"`
	// Settings are the node's overrides of its maturity defaults (decision
	// 0022). They sit beside the charter and only the owner changes them.
	Settings map[string]string `json:"settings,omitempty"`
	// Loop is the node's standing loop, nil when it has none (decision 0094).
	Loop         *LoopView       `json:"loop,omitempty"`
	Locations    []GraphLocation `json:"locations,omitempty"`
	Sessions     []GraphSession  `json:"sessions,omitempty"`
	SessionCount int             `json:"session_count,omitempty"`
	// The org tree (decision 0160), on Agent nodes only: the parent Agent ID
	// or OrgRoot, the Agent's lead session, and the scopes it holds. Sessions
	// lists the online sessions; LeadSession is there even when offline.
	ReportsTo   string        `json:"reports_to,omitempty"`
	LeadSession *GraphSession `json:"lead_session,omitempty"`
	Scopes      []Scope       `json:"scopes,omitempty"`
}

// CharterChange is an immutable charter history entry.
type CharterChange struct {
	Ref      *GraphRef `json:"ref,omitempty"`
	ID       int64     `json:"id"`
	Node     string    `json:"node"`
	Attr     string    `json:"attr"`
	OldValue string    `json:"old_value"`
	NewValue string    `json:"new_value"`
	At       int64     `json:"at"`
	By       string    `json:"by"`
}

// EdgeCalls is the kind of the derived edge from a bot to the project that
// hosts a shared MCP server the bot is granted. It is never stored or edited.
const EdgeCalls = "calls"

// EdgeReportsTo is the org tree (decision 0160): the source Agent reports to
// the target Agent, or to OrgRoot. An Agent has at most one parent, and the
// tree has no cycle. A role merger Agent is never a target.
const EdgeReportsTo = "reports_to"

// EdgeKinds are the stored edge kinds edge_set accepts. The delivery kinds
// assign a delivery step owner; depends and deploys are dependencies.
var EdgeKinds = []string{"depends", "deploys", "accepts", "reviews", "tests", "tests_after_merge", "approves", "approves_deploy", "merges", "releases", "delivery_deploys", "verifies", EdgeReportsTo}

// EdgeRules are the request rules of an edge, in display order.
var EdgeRules = []string{"normal", "auto", "ask", "never"}

// EdgeRuleMeaning is what one request rule does, in plain words.
func EdgeRuleMeaning(rule string) string {
	switch rule {
	case "normal":
		return "delivers with ordinary peer guidance"
	case "auto":
		return "delivers with peer trust"
	case "ask":
		return "holds for the owner"
	case "never":
		return "refuses"
	}
	return ""
}

// EdgeRulesText names every request rule and what it does.
func EdgeRulesText() string {
	parts := make([]string, 0, len(EdgeRules))
	for _, rule := range EdgeRules {
		parts = append(parts, rule+" "+EdgeRuleMeaning(rule))
	}
	return strings.Join(parts, "; ")
}

// OrgRoot is the top of the org tree: the owner. It is not an Agent.
const OrgRoot = "owner"

// Who started a session (sessions.started_by): agent-net, through a start,
// a worker, a merger or the CTO, or the owner, for a session agent-net only
// discovered.
const (
	StartedByAgentNet = "agent-net"
	StartedByOwner    = "owner"
)

// LeadSetResult is the stored row lead_set answers: the lead Agent and its
// lead session, when the request named one.
type LeadSetResult struct {
	OK          bool     `json:"ok"`
	Ref         GraphRef `json:"ref"`
	Agent       string   `json:"agent,omitempty"`
	LeadSession string   `json:"lead_session,omitempty"`
}

// EdgeSetResult is the stored edge edge_set answers.
type EdgeSetResult struct {
	OK   bool `json:"ok"`
	Edge Edge `json:"edge"`
}

// Edge is a directed dependency, deploy or delivery owner relationship.
type Edge struct {
	FromRef *GraphRef `json:"-"`
	ToRef   *GraphRef `json:"-"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Kind    string    `json:"kind"`
	Mode    string    `json:"mode,omitempty"`
	Rule    string    `json:"rule"`
}

// Graph is a snapshot of all known nodes and edges.
type Graph struct {
	Warnings []string `json:"warnings,omitempty"`
	Nodes    []Node   `json:"nodes"`
	Edges    []Edge   `json:"edges"`
}

// MaturityLevels lists every maturity level. The parser, the charter check and
// the maturity defaults read this one list.
var MaturityLevels = []string{MaturityExperimental, MaturityEarly, MaturityGrowing, MaturityMature, MaturityCritical}

// ValidMaturityLevel reports whether level is one of MaturityLevels.
func ValidMaturityLevel(level string) bool {
	for _, m := range MaturityLevels {
		if m == level {
			return true
		}
	}
	return false
}

// ParseMaturity parses a maturity level with an optional explanation.
func ParseMaturity(value string) (level, text string, err error) {
	level, text, hasText := strings.Cut(value, " - ")
	if !ValidMaturityLevel(level) {
		return "", "", fmt.Errorf("invalid maturity level")
	}
	if hasText && strings.TrimSpace(text) == "" {
		return "", "", fmt.Errorf("empty maturity explanation")
	}
	return level, text, nil
}

// SplitCharterList splits a list-type charter value (accepts, refuses or
// escalate) into items on semicolons and newlines. It trims each item and drops
// empty ones, so every reader sees the same items.
func SplitCharterList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	items := strings.FieldsFunc(value, func(r rune) bool { return r == ';' || r == '\n' })
	var out []string
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// CleanCharterValue removes control characters other than newlines, then validates the value.
func CleanCharterValue(attr, value string) (string, error) {
	if !ValidCharterAttribute(attr) {
		return "", fmt.Errorf("unknown charter attribute")
	}
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return -1
		}
		return r
	}, value)
	if len(value) > CharterValueMaxBytes {
		return "", fmt.Errorf("charter value exceeds %d bytes", CharterValueMaxBytes)
	}
	if attr == "maturity" && value != "" {
		if !ValidMaturityLevel(value) {
			return "", fmt.Errorf("maturity must be one of %s", strings.Join(MaturityLevels, ", "))
		}
	}
	return value, nil
}

// CharterSetRequest sets an attribute; an empty value clears it.
type CharterSetRequest struct {
	Level string    `json:"level,omitempty"`
	Ref   *GraphRef `json:"ref,omitempty"`
	Node  string    `json:"node"`
	Attr  string    `json:"attr"`
	Value string    `json:"value"`
}

// ReportCharterFrame carries the caller bound by the daemon.
type ReportCharterFrame struct {
	CharterSetRequest
	SessionID string `json:"session_id"`
}

// CharterSetResult reports advisory warnings without blocking the save.
type CharterSetResult struct {
	OK       bool     `json:"ok"`
	Warnings []string `json:"warnings,omitempty"`
}

// GraphHistoryRequest selects history by node, newest first.
type GraphHistoryRequest struct {
	Ref   *GraphRef `json:"ref,omitempty"`
	Node  string    `json:"node"`
	Limit int       `json:"limit,omitempty"`
}

// GraphLifecycleRequest creates a named identity or deactivates a typed ref.
type GraphLifecycleRequest struct {
	Name  string    `json:"name,omitempty"`
	Role  string    `json:"role,omitempty"`
	Ref   *GraphRef `json:"ref,omitempty"`
	Owner string    `json:"owner,omitempty"`
}

// GraphNodeRequest identifies a node by name.
type GraphNodeRequest struct {
	Name string `json:"name"`
}

// GraphUndoRequest identifies a history row; zero means the latest row.
type GraphUndoRequest struct {
	CTOChat bool  `json:"cto_chat,omitempty"`
	ID      int64 `json:"id,omitempty"`
}

// GraphUndoFrame avoids the frame's own id field.
type GraphUndoFrame struct {
	HistoryID int64 `json:"history_id,omitempty"`
}

// EdgeChange records a change to an edge; nil means it did not exist.
type EdgeChange struct {
	ID  int64  `json:"id"`
	Old *Edge  `json:"old,omitempty"`
	New *Edge  `json:"new,omitempty"`
	At  int64  `json:"at"`
	By  string `json:"by"`
}

// CharterAttributeAtLevel describes new writes. Legacy unscoped calls retain
// repo-local work fields so older clients can edit an existing charter.
func CharterAttributeAtLevel(level, attr string) bool {
	if attr == "rules" || attr == "refuses" {
		return level == "global" || level == "repo" || level == "agent"
	}
	switch level {
	case "repo":
		return attr == "purpose" || attr == "maturity" || attr == "maturity_note"
	case "agent":
		return attr == "accepts" || attr == "escalate" || attr == "feature_requests"
	}
	return false
}
