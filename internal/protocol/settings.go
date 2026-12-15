package protocol

import "encoding/json"

// OwnerActorHeader says who an owner-value write acts as, from the daemon to
// the gateway. The daemon sets it after its local owner checks; a request
// without it is the owner's own path.
const OwnerActorHeader = "X-Agent-Net-Actor"

// SettingsChange describes one explicitly stored value. A nil Expect means no row.
type SettingsChange struct {
	Key    string          `json:"key"`
	Level  string          `json:"level"`
	Scope  string          `json:"scope"`
	Item   string          `json:"item,omitempty"`
	Value  json.RawMessage `json:"value,omitempty"`
	Delete bool            `json:"delete,omitempty"`
	Expect json.RawMessage `json:"expect,omitempty"`
}
type SettingsWrite struct {
	Changes []SettingsChange `json:"changes"`
	Reason  string           `json:"reason"`
	By      string           `json:"by,omitempty"`
}
type SettingsResult struct {
	Revision int64 `json:"revision"`
}

type SettingsReadRequest struct {
	Key    string          `json:"key,omitempty"`
	Repo   string          `json:"repo,omitempty"`
	Target *SettingsTarget `json:"target,omitempty"`
}

// SettingsTarget names one settings level and, for repo and agent, its display
// name. The level disambiguates kinds: repo shop and agent shop are different
// targets. A machine uses its hostname or ID. Network takes no name.
type SettingsTarget struct {
	Level string `json:"level"`
	Name  string `json:"name,omitempty"`
}

// SettingsRef is a resolved target or a source of an effective value. Kind is
// network, repo, agent, machine, or recipe for the standard recipe. Names are
// presentation; ID is storage identity and never changes on rename.
type SettingsRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// SettingsTargetChoice is one typed candidate for an ambiguous name.
type SettingsTargetChoice struct {
	Ref  SettingsRef `json:"ref"`
	Name string      `json:"name"`
}

// SettingsTargetResolution is the one-time name lookup. Exactly one of Target
// and Choices is set. An unknown name is an error and never a guess.
type SettingsTargetResolution struct {
	Level   string                 `json:"level"`
	Name    string                 `json:"name,omitempty"`
	Target  *SettingsRef           `json:"target,omitempty"`
	Choices []SettingsTargetChoice `json:"choices,omitempty"`
}

type SettingView struct {
	Key             string          `json:"key"`
	Description     string          `json:"description"`
	Kind            string          `json:"kind"`
	Type            string          `json:"type"`
	Levels          []string        `json:"levels"`
	Values          []string        `json:"values,omitempty"`
	Live            bool            `json:"live"`
	Value           json.RawMessage `json:"value"`
	Source          string          `json:"source"`
	SourceLevel     string          `json:"source_level,omitempty"`
	SourceRef       *SettingsRef    `json:"source_ref,omitempty"`
	SourceLabel     string          `json:"source_label,omitempty"`
	Revision        int64           `json:"revision"`
	Explicit        json.RawMessage `json:"explicit,omitempty"`
	ExplicitNote    string          `json:"explicit_note,omitempty"`
	RecipeDigest    string          `json:"recipe_digest,omitempty"`
	ContextRevision int64           `json:"context_revision"`
	Target          *SettingsRef    `json:"target,omitempty"`
	DeliveryStep    *StepRef        `json:"delivery_step,omitempty"`
}
