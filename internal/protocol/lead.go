package protocol

// A session sends the blocked steps of its work to its lead instead of the
// owner (decision 0205). The Claude Code hint hook reads that lead for its own
// session when a tool call was denied, so the model sends the step to the lead
// with its context and carries on.

// MethodSessionLead is the local read. It is not an operator method: a session
// asks for its own lead, and it changes nothing.
const MethodSessionLead = "session_lead"

// SessionLeadRequest is MethodSessionLead. A plugin or MCP client is bound to
// its session and leaves Harness and NativeID empty. The command line (the
// Claude Code hook) names the session it runs for.
type SessionLeadRequest struct {
	Harness  string `json:"harness,omitempty"`
	NativeID string `json:"native_id,omitempty"`
}

// SessionLeadResult answers MethodSessionLead. LeadSession is empty when the
// session has no lead to send to, or the session is the lead itself.
type SessionLeadResult struct {
	Lead        string `json:"lead,omitempty"`
	LeadSession string `json:"lead_session,omitempty"`
}

// QuerySessionLead is the gateway read behind MethodSessionLead. It takes a
// gateway session ID, because the daemon resolves the harness's native ID
// first.
type QuerySessionLead struct {
	SessionID string `json:"session_id"`
}
