package gateway

import (
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// errCallsEdge is the answer to any edit of a "calls" edge. The edge is derived
// from the bot's grants on read, so only a grant changes it.
var errCallsEdge = reject("a calls edge comes from the bot's grants; change the grant in Connected apps")

// refuseBotLead stops a bot or a merger from becoming the owner or lead of a
// Team or Repo. A bot reads no charter by itself and cannot take orders, so it
// cannot lead. A merger merges for its Repo's lead; it leads no one (decision
// 0160).
func refuseBotLead(tx *sql.Tx, agent string) error {
	var role string
	if err := tx.QueryRow(`SELECT COALESCE((SELECT role FROM agents WHERE id=? AND role IN ('bot','merger')),'')`, agent).Scan(&role); err != nil {
		return err
	}
	if role != "" {
		return reject("a %s can never be a Team or Repo lead", role)
	}
	return nil
}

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
	rows, err := s.db.Query(`SELECT id,client_name,created_at,last_used_at,grants FROM apps WHERE kind='bot' AND revoked_at IS NULL ORDER BY created_at,id`)
	if err != nil {
		return err
	}
	type bot struct {
		id       string
		grants   []string
		children []*protocol.NodeBot
	}
	var bots []bot
	for rows.Next() {
		var id, client, raw string
		var created int64
		var used sql.NullInt64
		if err = rows.Scan(&id, &client, &created, &used, &raw); err != nil {
			rows.Close()
			return err
		}
		var grants []string
		if err = json.Unmarshal([]byte(raw), &grants); err != nil {
			rows.Close()
			return err
		}
		n := byRef[protocol.GraphRef{Kind: "agent", ID: id}]
		if n == nil {
			continue
		}
		n.Bot = &protocol.NodeBot{Client: client, ConnectedAt: created, LastUsedAt: used.Int64}
		b := bot{id: id, grants: grants}
		// A name of the bot (decision 0118) is a child node with the app's
		// details. It draws no calls edge of its own: the app's node has them.
		for ref, child := range byRef {
			if ref.Kind == "agent" && strings.HasPrefix(ref.ID, id+"/") && child.Role == "bot" {
				child.Bot = &protocol.NodeBot{Client: client, ConnectedAt: created, LastUsedAt: used.Int64, Parent: id}
				b.children = append(b.children, child.Bot)
			}
		}
		bots = append(bots, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(bots) == 0 {
		return err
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
