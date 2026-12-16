package protocol

// QueryGraph picks the owner's graph read, graph.get. Typed or Ref selects the
// typed projection, Root limits it to one subtree of the org tree, and All also
// shows the inactive implicit nodes.
type QueryGraph struct {
	Ref   *GraphRef `json:"ref,omitempty"`
	Typed bool      `json:"typed,omitempty"`
	All   bool      `json:"all,omitempty"`
	// Root limits graph.get to one subtree of the org tree: an Agent ID, or
	// OrgRoot for every Agent under the owner.
	Root string `json:"root,omitempty"`
}

// CTONodeName is the fixed name of the CTO node on the Graph. The CTO has no
// editable charter and is not a project.
const CTONodeName = "CTO"
