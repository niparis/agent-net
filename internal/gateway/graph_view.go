package gateway

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// handleGraphView answers "query.graph" from a machine's daemon.
func (g *Gateway) handleGraphView(raw []byte) (any, error) {
	p, err := decode[protocol.QueryGraph](raw)
	if err != nil {
		return nil, reject("bad query.graph")
	}
	if p.Typed || p.Ref != nil || (p.AutoTyped && g.store.graphRefsOn.Load()) {
		graph, err := g.store.GraphForRefWithPlaces(p.Ref, p.Places)
		if err != nil {
			return nil, err
		}
		out := protocol.GraphView{Nodes: graph.Nodes, Edges: graph.Edges, Warnings: graph.Warnings, Changes: []protocol.CharterChange{}}
		for _, n := range graph.Nodes {
			if n.Ref == nil || (n.Ref.Kind != "repo" && n.Ref.Kind != "agent") {
				continue
			}
			history, err := g.store.RefCharterHistory(*n.Ref, protocol.GraphHistoryPerNode)
			if err != nil {
				return nil, err
			}
			out.Changes = append(out.Changes, history...)
		}
		return out, nil
	}
	return g.store.graphView(p.Project, protocol.GraphHistoryPerNode, p.All)
}
