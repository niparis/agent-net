package gateway

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	"github.com/niparis/agent-net/internal/protocol"
)

// The MCP registry. A row keeps how to start or reach a server (never a
// secret: headers name an env var or a file), who hosts it, who added it, and
// the last health and tool list its host reported.

// specOf is the part of a server that is stored as JSON in the spec column.
func specOf(s protocol.MCPServer) []byte {
	keep := protocol.MCPServer{Transport: s.Transport, Command: s.Command, Args: s.Args, Env: s.Env,
		URL: s.URL, Headers: s.Headers, TimeoutSec: s.TimeoutSec, AllowedTools: s.AllowedTools}
	b, _ := json.Marshal(keep)
	return b
}

func mcpServer(row dbnodes.MCPServerRow) (protocol.MCPServer, error) {
	s := protocol.MCPServer{Name: row.Name, NodeID: row.NodeID, Hostname: row.Hostname, AddedByNode: row.AddedByNode,
		AddedBySession: row.AddedBySession, AddedByHarness: row.AddedByHarness, AddedAt: row.AddedAt,
		Health: row.Health, HealthDetail: row.HealthDetail, HealthAt: row.HealthAt}
	var kept protocol.MCPServer
	if err := json.Unmarshal([]byte(row.Spec), &kept); err != nil {
		return s, err
	}
	s.Transport, s.Command, s.Args, s.Env = kept.Transport, kept.Command, kept.Args, kept.Env
	s.URL, s.Headers, s.TimeoutSec = kept.URL, kept.Headers, kept.TimeoutSec
	s.AllowedTools = kept.AllowedTools
	s.Enabled = row.Enabled == 1
	if err := json.Unmarshal([]byte(row.Tools), &s.Tools); err != nil {
		return s, err
	}
	return s, nil
}

// AddMCPServer stores a new server. The name must be free.
func (s *Store) AddMCPServer(srv protocol.MCPServer) error { return s.addMCPServer(srv, true) }

func (s *Store) addMCPServer(srv protocol.MCPServer, enabled bool) error {
	enabledInt := int64(0)
	if enabled {
		enabledInt = 1
	}
	if err := srv.Validate(); err != nil {
		return reject("%v", err)
	}
	srv.Tools = srv.AllowedOnly(srv.Tools)
	sort.Slice(srv.Tools, func(i, j int) bool { return srv.Tools[i].Name < srv.Tools[j].Name })
	tools, _ := json.Marshal(srv.Tools)
	if srv.Tools == nil {
		tools = []byte("[]")
	}
	if srv.Health == "" {
		srv.Health = protocol.HealthUnknown
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = dbnodes.On(tx).InsertMCPServer(stmtCtx, dbnodes.InsertMCPServerParams{
		Name: srv.Name, NodeID: srv.NodeID, Spec: specOf(srv), Enabled: enabledInt, AddedByNode: srv.AddedByNode,
		AddedBySession: srv.AddedBySession, AddedByHarness: srv.AddedByHarness, AddedAt: s.now().UnixNano(),
		Health: srv.Health, HealthDetail: srv.HealthDetail, HealthAt: s.now().UnixNano(), Tools: tools})
	if err != nil {
		// The store has one connection: end the transaction before reading.
		tx.Rollback()
		if _, ok, _ := s.MCPServer(srv.Name); ok {
			return reject("an MCP server named %q already exists", srv.Name)
		}
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.Event("mcp.added", srv.AddedByNode, srv.AddedBySession, "", srv.Name+" on "+srv.NodeID)
	return nil
}

// MCPServer returns one server by name.
func (s *Store) MCPServer(name string) (protocol.MCPServer, bool, error) {
	row, err := dbnodes.On(s.db).MCPServer(stmtCtx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.MCPServer{}, false, nil
	}
	if err != nil {
		return protocol.MCPServer{}, false, err
	}
	srv, err := mcpServer(row)
	return srv, err == nil, err
}

// MCPServers lists every server, by name.
func (s *Store) MCPServers() ([]protocol.MCPServer, error) {
	rows, err := dbnodes.On(s.db).MCPServers(stmtCtx)
	if err != nil {
		return nil, err
	}
	var out []protocol.MCPServer
	for _, row := range rows {
		srv, err := mcpServer(dbnodes.MCPServerRow(row))
		if err != nil {
			return nil, err
		}
		out = append(out, srv)
	}
	return out, nil
}

// RemoveMCPServer deletes a server and reports whether it existed.
func (s *Store) RemoveMCPServer(name, byNode, bySession string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	n, err := dbnodes.On(tx).DeleteMCPServer(stmtCtx, name)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if n == 1 {
		s.Event("mcp.removed", byNode, bySession, "", name)
	}
	return n == 1, nil
}

// SetMCPEnabled turns a server on or off and reports whether it existed.
func (s *Store) SetMCPEnabled(name string, enabled bool, byNode, bySession string) (bool, error) {
	v := int64(0)
	if enabled {
		v = 1
	}
	n, err := dbnodes.On(s.db).SetMCPEnabled(stmtCtx, dbnodes.SetMCPEnabledParams{Enabled: v, Name: name})
	if err != nil {
		return false, err
	}
	if n == 1 {
		kind := "mcp.disabled"
		if enabled {
			kind = "mcp.enabled"
		}
		s.Event(kind, byNode, bySession, "", name)
	}
	return n == 1, nil
}

// SetMCPReport records a host's health and tool list for a server. It returns
// whether the tool list changed. When tools is nil the cached list is kept
// (a failed check does not wipe it).
func (s *Store) SetMCPReport(name, health, detail string, tools []protocol.MCPTool) (toolsChanged bool, err error) {
	srv, ok, err := s.MCPServer(name)
	if err != nil || !ok {
		return false, err
	}
	if tools == nil {
		tools = srv.Tools
	}
	tools = srv.AllowedOnly(tools)
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	old, _ := json.Marshal(srv.Tools)
	cur, _ := json.Marshal(tools)
	if len(tools) == 0 {
		cur = []byte("[]")
	}
	if len(srv.Tools) == 0 {
		old = []byte("[]")
	}
	toolsChanged = !bytes.Equal(old, cur)
	err = dbnodes.On(s.db).SetMCPReport(stmtCtx, dbnodes.SetMCPReportParams{
		Health: health, HealthDetail: detail, HealthAt: s.now().UnixNano(), Tools: cur, Name: name})
	return toolsChanged, err
}

// NodeByHostOrID finds a node by its ID or, if that fails, by host name. A host
// name shared by several nodes is refused.
func (s *Store) NodeByHostOrID(s2 string) (string, error) {
	q := dbnodes.On(s.db)
	id, err := q.NodeIDByID(stmtCtx, s2)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	ids, err := q.NodeIDsByHostname(stmtCtx, s2)
	if err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", reject("no node or host named %q", s2)
	case 1:
		return ids[0], nil
	}
	return "", reject("%d nodes are named %q; use a node ID", len(ids), s2)
}
