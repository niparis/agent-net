package protocol

// GraphRead is the "graph.read" frame: a daemon asks the gateway for the graph
// of one node, or for all of it. The answer is GraphGot. The graph is visible
// to every enrolled machine (decision 0022), so this is not an owner method.
type GraphRead struct {
	Ref     *GraphRef `json:"ref,omitempty"`
	Typed   bool      `json:"typed,omitempty"`
	Project string    `json:"project,omitempty"` // a node name; empty means all
	// Also asks the gateway to add the other nodes that share Project's name
	// (a repo and an agent can) after the node found by name. Only the public
	// read sets it; the per-turn charter read does not.
	Also bool `json:"also,omitempty"`
	// Root limits the typed read to one subtree of the org tree.
	Root string `json:"root,omitempty"`
	// NewSession asks for Project's node with the charter a session that is
	// not registered yet will read: global, repo and its Agent. An older
	// gateway ignores it and answers with the repo's charter.
	NewSession *NewSessionRead `json:"new_session,omitempty"`
}

// NewSessionRead names the Agent chosen for a session that is being started.
// Empty means the Repo's default.
type NewSessionRead struct {
	Agent string `json:"agent,omitempty"`
}

// GraphGot answers "graph.read": the node's charter and the nodes and edges
// that touch it, or the whole graph when Project was empty.
type GraphGot struct {
	Graph Graph `json:"graph"`
}
