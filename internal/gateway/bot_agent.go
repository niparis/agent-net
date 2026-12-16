package gateway

import (
	"encoding/json"
	"strings"

	dbapps "github.com/niparis/agent-net/internal/db/apps"
	"github.com/niparis/agent-net/internal/protocol"
)

// refuseBotLead lives in internal/org.

// addBotGraph fills the bot details of the bot nodes and adds the derived
// "calls" edges. Both come from the apps table and the shared MCP registry,
// read once for all bots, so a Graph read costs the same however many bots
// there are. The edges are never stored; the grant is the only way to change
// them.
//
// An edge goes from the bot to the project the granted server belongs to: the
// one project of the server's assignment, or else the project named like the
// server. A server with neither draws no edge (the Graph has no machine
// nodes); the node's "can call" list still names it.
func (s *Store) addBotGraph(g *protocol.Graph, byRef map[protocol.GraphRef]*protocol.Node) error {
	rows, err := dbapps.On(s.db).BotApps(stmtCtx)
	if err != nil {
		return err
	}
	type bot struct {
		id       string
		grants   []string
		children []*protocol.NodeBot
	}
	var bots []bot
	for _, row := range rows {
		var grants []string
		if err = json.Unmarshal([]byte(row.Grants), &grants); err != nil {
			return err
		}
		n := byRef[protocol.GraphRef{Kind: "agent", ID: row.ID}]
		if n == nil {
			continue
		}
		n.Bot = &protocol.NodeBot{Client: row.ClientName, ConnectedAt: row.CreatedAt, LastUsedAt: row.LastUsedAt.Int64}
		b := bot{id: row.ID, grants: grants}
		// A name of the bot (decision 0118) is a child node with the app's
		// details. It draws no calls edge of its own: the app's node has them.
		for ref, child := range byRef {
			if ref.Kind == "agent" && strings.HasPrefix(ref.ID, row.ID+"/") && child.Role == "bot" {
				child.Bot = &protocol.NodeBot{Client: row.ClientName, ConnectedAt: row.CreatedAt, LastUsedAt: row.LastUsedAt.Int64, Parent: row.ID}
				b.children = append(b.children, child.Bot)
			}
		}
		bots = append(bots, b)
	}
	if len(bots) == 0 {
		return nil
	}
	var servers map[string]protocol.MCPServer
	for _, b := range bots {
		n := byRef[protocol.GraphRef{Kind: "agent", ID: b.id}]
		for _, grant := range b.grants {
			name, ok := protocol.ParseMCPServerGrant(grant)
			if !ok {
				continue
			}
			n.Bot.CanCall = append(n.Bot.CanCall, name)
			if servers == nil {
				list, err := s.MCPServers()
				if err != nil {
					return err
				}
				servers = map[string]protocol.MCPServer{}
				for _, srv := range list {
					servers[srv.Name] = srv
				}
			}
			if srv, found := servers[name]; !found || !srv.Enabled {
				continue
			}
			repo := name
			if byRef[protocol.GraphRef{Kind: "repo", ID: repo}] == nil {
				continue
			}
			from, to := protocol.GraphRef{Kind: "agent", ID: b.id}, protocol.GraphRef{Kind: "repo", ID: repo}
			g.Edges = append(g.Edges, protocol.Edge{From: from.ID, To: to.ID, Kind: protocol.EdgeCalls, FromRef: &from, ToRef: &to})
		}
		for _, c := range b.children {
			c.CanCall = n.Bot.CanCall
		}
	}
	return nil
}
