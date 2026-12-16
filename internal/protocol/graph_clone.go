package protocol

import (
	"maps"
	"slices"
)

// Clone returns a copy of g that shares no slice, map or pointer with it.
// Cached reads copy the graph on every hit, and copying it through reflect cost
// too much. A new field that holds a reference must be copied here;
// TestGraphCloneIsDeep fails until it is.
func (g Graph) Clone() Graph {
	g.Warnings = slices.Clone(g.Warnings)
	g.Nodes = slices.Clone(g.Nodes)
	for i := range g.Nodes {
		g.Nodes[i].cloneRefs()
	}
	g.Edges = slices.Clone(g.Edges)
	for i := range g.Edges {
		e := &g.Edges[i]
		e.FromRef, e.ToRef = clonePointer(e.FromRef), clonePointer(e.ToRef)
	}
	return g
}

// cloneRefs replaces everything n points to with copies, in place.
func (n *Node) cloneRefs() {
	n.Active = clonePointer(n.Active)
	n.Ref, n.Owner, n.Lead = clonePointer(n.Ref), clonePointer(n.Owner), clonePointer(n.Lead)
	n.Bot = clonePointer(n.Bot)
	if n.Bot != nil {
		n.Bot.CanCall = slices.Clone(n.Bot.CanCall)
	}
	n.Place = clonePointer(n.Place)
	n.Settings = maps.Clone(n.Settings)
	n.Loop = clonePointer(n.Loop)
	n.Locations = slices.Clone(n.Locations)
	n.Sessions = slices.Clone(n.Sessions)
	n.LeadSession = clonePointer(n.LeadSession)
	n.Scopes = slices.Clone(n.Scopes)
}

// clonePointer copies what p points to, one level deep.
func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
