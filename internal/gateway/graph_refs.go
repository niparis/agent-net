package gateway

import (
	"strings"

	"github.com/niparis/agent-net/internal/upgrade"
)

// SetNodeGraphRefs records every hello, including a downgraded daemon's report.
// The version it reports is stored by SetNodeHello, in nodes.version, from the
// same hello.
func (s *Store) SetNodeGraphRefs(node, version string, supported bool) error {
	_, release := upgrade.ParseRelease(version)
	supported = supported && release
	_, err := s.db.Exec(`UPDATE nodes SET graph_refs_supported=? WHERE id=?`, supported, node)
	return err
}

// EnableTypedGraph is called once when the gateway process starts. Tests that
// build a gateway with New leave the Graph as the database has it.
func (g *Gateway) EnableTypedGraph() error { return g.store.enableGraphRefs() }

func (s *Store) graphFrameAllowed(nc *nodeConn, typ string) error {
	on, err := s.graphRefsEnabled()
	if err != nil || !on || typ == "hello" {
		return err
	}
	if !nc.graphRefs.Load() {
		// Legacy and development daemons still need normal traffic, including
		// upgrades. Do not let them use Graph operations whose identities may
		// be ambiguous after the typed cutover.
		for _, prefix := range []string{"graph.", "charter.", "edge.", "cto.graph_"} {
			if strings.HasPrefix(typ, prefix) {
				return reject("upgrade required: daemon must report typed Graph support in hello")
			}
		}
		switch typ {
		case "lead.set", "scope.set", "scope.remove", "query.graph", "node.add", "node.remove", "repo.create", "repo.archive", "agent.create", "agent.tombstone":
			return reject("upgrade required: daemon must report typed Graph support in hello")
		}
	}
	return nil
}
