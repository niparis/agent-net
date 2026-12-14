package gateway

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// handleGraphRead serves "graph.read".
func (g *Gateway) handleGraphRead(raw []byte) (any, error) {
	p, err := decode[protocol.GraphRead](raw)
	if err != nil {
		return nil, reject("bad graph.read")
	}
	var graph protocol.Graph
	if p.Typed || p.Ref != nil || p.Root != "" {
		graph, err = g.store.GraphForRoot(p.Ref, p.Root)
	} else {
		graph, err = g.store.GraphFor(p.Project)
		if err == nil && p.NewSession != nil {
			graph, err = g.store.withNewSessionCharter(graph, p.Project, p.NewSession.Agent)
		}
		if err == nil && p.Also && p.Project != "" {
			var more []protocol.Node
			if more, err = g.store.sameNameNodes(p.Project, graph); err == nil {
				graph.Nodes = append(graph.Nodes, more...)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return protocol.GraphGot{Graph: graph}, nil
}

// relationForDelivery is the relation line the gateway puts on a request. Only
// a request gets one: a reply is information, and a notification is not a
// request.
func (g *Gateway) relationForDelivery(m protocol.Message) string {
	if m.Type != protocol.TypeRequest {
		return ""
	}
	rel, err := g.store.RelationFor(m.From, m.To)
	if err != nil {
		return ""
	}
	return rel
}
