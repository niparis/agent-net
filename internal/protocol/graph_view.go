package protocol

// QueryGraph asks for a snapshot of the component graph. An empty Project means
// every node. A project name keeps that node and the nodes on an edge with it.
type QueryGraph struct {
	Ref *GraphRef `json:"ref,omitempty"`
	// AutoTyped selects the typed projection only after the persisted cutover.
	AutoTyped bool   `json:"auto_typed,omitempty"`
	Typed     bool   `json:"typed,omitempty"`
	Project   string `json:"project,omitempty"`
	All       bool   `json:"all,omitempty"`
	// Places asks the gateway to attach each record's place in the authority
	// tree. The TUI's Graph sets it; other readers leave it off.
	Places bool `json:"places,omitempty"`
	// Root limits graph.get to one subtree of the org tree: an Agent ID, or
	// OrgRoot for every Agent under the owner.
	Root string `json:"root,omitempty"`
}

// GraphView is a read-only snapshot of the graph: nodes with their charters,
// and their edges.
type GraphView struct {
	Warnings []string `json:"warnings,omitempty"`
	Nodes    []Node   `json:"nodes"`
	Edges    []Edge   `json:"edges"`
}

// CTONodeName is the fixed name of the CTO node on the Graph. The CTO has no
// editable charter and is not a project.
const CTONodeName = "CTO"
