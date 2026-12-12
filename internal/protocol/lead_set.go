package protocol

// LeadSetRequest sets or clears the lead of a Repo.
type LeadSetRequest struct {
	Ref   GraphRef  `json:"ref"`
	Lead  *GraphRef `json:"lead"`
	Owner string    `json:"owner,omitempty"`
}

// RepoAgentLimit is a snapshot of the live non-worker agent count.
type RepoAgentLimit struct {
	MaxAgents  int  `json:"max_agents"`
	AgentCount int  `json:"agent_count"`
	OverMax    bool `json:"over_max"`
}
