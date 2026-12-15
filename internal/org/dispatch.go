package org

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// Decode reads one frame into T and ignores fields T does not have.
func Decode[T any](raw []byte) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

// frameEnvelopeFields sit next to the method arguments in every flat frame.
// The daemon also adds by as attribution; a method whose request struct has a
// by argument keeps it.
var frameEnvelopeFields = []string{"id", "type", "via", "by"}

// DecodeOperator reads one operator method's arguments into T. Unknown
// arguments are refused and named: a caller must never believe a field such
// as dry_run exists when the method would drop it. The frame's own fields and
// daemon attribution are skipped, so only the method's arguments are checked.
//
// Only the owner and CTO actions that reach the gateway through the operator
// path use it. Every other frame keeps the tolerant decode: a newer daemon
// may add a field while an older gateway still runs (a rolling upgrade), and
// the extra map round trip must not run on the hot path.
func DecodeOperator[T any](raw []byte) (T, error) {
	var v T
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return v, err
	}
	known := frameArgumentNames(reflect.TypeOf(v))
	hasArgument := map[string]bool{}
	for _, name := range known {
		hasArgument[name] = true
	}
	for _, key := range frameEnvelopeFields {
		if key == "by" && hasArgument[key] {
			continue
		}
		delete(fields, key)
	}
	args, err := json.Marshal(fields)
	if err != nil {
		return v, err
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		if named := namedUnknownArgument(raw, err, reflect.TypeOf(v)); named != "" {
			return v, reject("%s", named)
		}
		return v, err
	}
	return v, nil
}

// namedUnknownArgument turns the decoder's unknown-field error into one that
// names the operator method and the arguments it does accept. It is empty for
// every other decode error.
func namedUnknownArgument(raw []byte, err error, rt reflect.Type) string {
	const marker = `unknown field "`
	text := err.Error()
	start := strings.Index(text, marker)
	if start < 0 {
		return ""
	}
	rest := text[start+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	field := rest[:end]
	var header struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &header)
	method := strings.ReplaceAll(header.Type, ".", "_")
	known := frameArgumentNames(rt)
	if method == "" {
		if len(known) == 0 {
			return fmt.Sprintf("unknown argument %q", field)
		}
		return fmt.Sprintf("unknown argument %q; known: %s", field, strings.Join(known, ", "))
	}
	if len(known) == 0 {
		return fmt.Sprintf("unknown argument %q for %s", field, method)
	}
	return fmt.Sprintf("unknown argument %q for %s; known: %s", field, method, strings.Join(known, ", "))
}

// frameArgumentNames lists the JSON names T accepts, including fields promoted
// from an embedded request struct.
func frameArgumentNames(rt reflect.Type) []string {
	if rt == nil {
		return nil
	}
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		return nil
	}
	var names []string
	seen := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(rt reflect.Type) {
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")[0]
			if f.Anonymous && tag == "" {
				ft := f.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					walk(ft)
					continue
				}
			}
			if tag == "-" {
				continue
			}
			if f.PkgPath != "" {
				continue
			}
			name := tag
			if name == "" {
				name = f.Name
			}
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	walk(rt)
	return names
}

// The authenticated daemon supplies the actor after its local owner checks.
// A missing actor is the owner; any other name is checked by the store, so a
// name the store does not know is refused instead of accepted as the owner.
func GraphActor(raw json.RawMessage) string {
	var p struct {
		By string `json:"by"`
	}
	if json.Unmarshal(raw, &p) != nil || p.By == "" {
		return "owner"
	}
	return p.By
}

// beginTx starts a transaction that ends with ctx, when the database can.
func (s *Store) beginTx(ctx context.Context) (*sql.Tx, error) {
	if db, ok := s.db.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}); ok {
		return db.BeginTx(ctx, nil)
	}
	return s.db.Begin()
}

// Dispatch serves the org, graph, charter, scope, lead and permission frames of
// one node. ok is false for every other frame.
func (c *Coordinator) Dispatch(ctx context.Context, nodeID, typ string, raw []byte) (any, bool, error) {
	data, err := c.serve(ctx, nodeID, typ, raw)
	if errors.Is(err, errOtherFrame) {
		return nil, false, nil
	}
	return data, true, err
}

var errOtherFrame = errors.New("not an org frame")

func (c *Coordinator) serve(ctx context.Context, nodeID, typ string, raw []byte) (any, error) {
	st := c.store
	switch typ {
	case "query.graph":
		return c.HandleGraphView(raw)
	case "graph.read":
		return c.HandleGraphRead(raw)
	case "session.lead_folders":
		p, err := Decode[protocol.LeadFolders](raw)
		if err != nil {
			return nil, reject("bad session.lead_folders")
		}
		return struct{}{}, st.ReportLeadFolders(nodeID, p.Gone)
	case protocol.FramePermissionTrustAsk:
		var p protocol.PermissionTrustAsk
		if json.Unmarshal(raw, &p) != nil || p.Path == "" {
			return nil, reject("bad permission.trust_ask")
		}
		c.RaiseTrustAsk(p.Session, nodeID, st.hostname(nodeID), p.Path, p.Project, p.Owner, p.MCPServers)
		return map[string]bool{"raised": true}, nil
	case protocol.FramePermissionOwnerApply:
		// The owner's operator path, or the CTO's process-checked one, on the
		// owner's quoted words. The daemon sends it only from
		// those paths; the owner session it names is checked here.
		var p protocol.PermissionOwnerApplyFrame
		if json.Unmarshal(raw, &p) != nil || !c.ValidToolOwner(nodeID, p.Owner) {
			return nil, reject("owner authority required")
		}
		return c.OwnerApplyPermission(ctx, p)
	case "cto.graph_latest":
		id, err := st.CTOLastGraphID()
		return map[string]int64{"id": id}, err
	case "cto.graph_history":
		var p struct {
			After int64 `json:"after"`
		}
		if json.Unmarshal(raw, &p) != nil || p.After < 0 {
			return nil, reject("bad CTO history")
		}
		return st.CTOGraphHistory(p.After)
	case "graph.get":
		p, err := DecodeOperator[protocol.QueryGraph](raw)
		if err != nil {
			return nil, err
		}
		if p.Typed || p.Ref != nil || p.Root != "" {
			return st.GraphForRoot(p.Ref, p.Root)
		}
		return st.VisibleGraph(p.All)
	case "charter.validate":
		p, err := DecodeOperator[protocol.CharterSetRequest](raw)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, st.SetLevelCharter(p, "owner", true)
	case "charter.report_set":
		p, err := Decode[protocol.ReportCharterFrame](raw)
		if err != nil || p.SessionID == "" {
			return nil, reject("bad charter.report_set")
		}
		if err := st.SetReportCharter(nodeID, p.SessionID, p.CharterSetRequest); err != nil {
			return nil, err
		}
		c.dispatchStepTasks(ctx)
		return protocol.CharterSetResult{OK: true}, nil
	case "charter.set":
		p, err := DecodeOperator[protocol.CharterSetRequest](raw)
		if err != nil {
			return nil, err
		}
		if err := st.SetLevelCharter(p, GraphActor(raw), false); err != nil {
			return nil, err
		}
		c.dispatchStepTasks(ctx)
		result := protocol.CharterSetResult{OK: true}
		if graph, err := st.Graph(); err == nil {
			for _, node := range graph.Nodes {
				if node.Name == p.Node {
					result.Warnings = protocol.CharterWarnings(node.Charter)
					break
				}
			}
		}
		return result, nil
	case "charter.history":
		p, err := DecodeOperator[protocol.GraphHistoryRequest](raw)
		if err != nil {
			return nil, err
		}
		if p.Node == "" && p.Ref == nil {
			return nil, reject("bad charter.history")
		}
		if p.Ref != nil {
			return st.RefCharterHistory(*p.Ref, p.Limit)
		}
		return st.CharterHistory(p.Node, p.Limit)
	case "lead.set":
		p, err := DecodeOperator[protocol.LeadSetRequest](raw)
		if err != nil {
			return nil, err
		}
		if !c.ValidToolOwner(nodeID, p.Owner) {
			return nil, reject("owner authority required")
		}
		if err = st.SetLead(p, GraphActor(raw), false); err != nil {
			return map[string]bool{"ok": false}, err
		}
		return st.StoredLead(p.Ref)
	case "scope.set", "scope.remove":
		p, err := DecodeOperator[protocol.ScopeSetRequest](raw)
		if err != nil {
			return nil, err
		}
		if !c.ValidToolOwner(nodeID, p.Owner) {
			return nil, reject("owner authority required")
		}
		if typ == "scope.set" {
			return st.SetScope(p, GraphActor(raw), false)
		}
		return st.RemoveScope(p, GraphActor(raw), false)
	case "repo.create", "repo.archive", "agent.create", "agent.tombstone":
		if err := st.RequireGraphRefs(); err != nil {
			return nil, err
		}
		p, err := DecodeOperator[protocol.GraphLifecycleRequest](raw)
		if err != nil {
			return nil, err
		}
		if !c.ValidToolOwner(nodeID, p.Owner) {
			return nil, reject("owner authority required")
		}
		err = st.GraphLifecycle(typ, p, GraphActor(raw), false)
		return map[string]any{"ok": err == nil, "retained": "Charters, settings, offline sessions and run and delivery history remain attached; an archived repo keeps its owner. Active edges and assignments must first be removed."}, err
	case "node.add", "node.remove":
		p, err := DecodeOperator[protocol.GraphNodeRequest](raw)
		if err != nil {
			return nil, err
		}
		if p.Name == "" {
			return nil, reject("bad node request")
		}
		if typ == "node.add" {
			err = st.AddArchitect(p.Name, GraphActor(raw))
		} else {
			err = st.RemoveArchitect(p.Name, GraphActor(raw))
		}
		return map[string]bool{"ok": true}, err
	case "edge.validate":
		p, err := DecodeOperator[protocol.Edge](raw)
		if err != nil {
			return nil, err
		}
		if p.FromRef != nil || p.ToRef != nil {
			if err := st.RequireGraphRefs(); err != nil {
				return nil, err
			}
			if err := ValidateEdgeRefs(p); err != nil {
				return nil, err
			}
		}
		tx, err := st.beginTx(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if err := SetEdgeTx(tx, p, "owner", st.now().UnixNano()); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	case "edge.set", "edge.remove":
		p, err := DecodeOperator[protocol.Edge](raw)
		if err != nil {
			return nil, err
		}
		if p.FromRef != nil || p.ToRef != nil {
			if err := st.RequireGraphRefs(); err != nil {
				return nil, err
			}
			if err := ValidateEdgeRefs(p); err != nil {
				return nil, err
			}
		}
		if typ == "edge.set" {
			err = st.SetEdge(p, GraphActor(raw))
		} else {
			err = st.RemoveEdge(p, GraphActor(raw))
		}
		if err != nil {
			return map[string]bool{"ok": true}, err
		}
		c.dispatchStepTasks(ctx)
		if typ == "edge.remove" {
			return map[string]bool{"ok": true}, nil
		}
		stored, err := st.StoredEdge(p)
		return protocol.EdgeSetResult{OK: true, Edge: stored}, err
	case "delivery.owner.set":
		p, err := DecodeOperator[protocol.DeliveryOwnerSetRequest](raw)
		if err != nil {
			return nil, err
		}
		err = st.SetDeliveryOwner(p, GraphActor(raw))
		if err == nil {
			c.dispatchStepTasks(ctx)
		}
		return map[string]bool{"ok": true}, err
	case "edge.history":
		p, err := DecodeOperator[protocol.GraphHistoryRequest](raw)
		if err != nil {
			return nil, err
		}
		if p.Ref != nil {
			return st.RefEdgeHistory(*p.Ref, p.Limit)
		}
		return st.EdgeHistory(p.Node, p.Limit)
	case "graph.undo":
		p, err := DecodeOperator[protocol.GraphUndoFrame](raw)
		if err != nil {
			return nil, err
		}
		if p.HistoryID < 0 {
			return nil, reject("bad graph.undo")
		}
		err = st.GraphUndo(p.HistoryID, GraphActor(raw))
		if err == nil {
			c.dispatchStepTasks(ctx)
		}
		return map[string]bool{"ok": true}, err
	case "node.settings.get":
		p, err := DecodeOperator[protocol.NodeSettingsGetRequest](raw)
		if err != nil {
			return nil, err
		}
		if p.Node == "" {
			return nil, reject("bad node.settings.get")
		}
		return st.NodeSettings(p.Node)
	case "node.settings.set":
		p, err := DecodeOperator[protocol.NodeSettingsSetRequest](raw)
		if err != nil {
			return nil, err
		}
		if (p.Node == "" && p.Ref == nil) || p.Setting == "" {
			return nil, reject("bad node.settings.set")
		}
		actor := GraphActor(raw)
		if _, moved := deliveryNodeKeys[p.Setting]; moved {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return nil, reject("bad node.settings.set")
			}
			// Old daemons omitted by. If it is present, it must be a known
			// settings writer, never an implicit owner or the cutover actor.
			if supplied, ok := fields["by"]; ok {
				actor = ""
				if err := json.Unmarshal(supplied, &actor); err != nil || !SettingsActor(actor) {
					return nil, reject("invalid settings actor")
				}
			}
		}
		if p.Ref != nil {
			if err := st.SetNodeSettingRef(*p.Ref, p.Setting, p.Value, actor); err != nil {
				return nil, err
			}
			c.dispatchStepTasks(ctx)
			return st.NodeSettingsRef(*p.Ref)
		}
		if err := st.SetNodeSetting(p.Node, p.Setting, p.Value, actor); err != nil {
			return nil, err
		}
		c.dispatchStepTasks(ctx)
		return st.NodeSettings(p.Node)
	case "charter.global":
		// The owner's global level, for a connection that has no session yet.
		// Charters and rules are public, so any node may read it.
		global, err := st.GlobalCharter()
		if err != nil {
			return nil, err
		}
		return protocol.GlobalCharterGot{Global: global}, nil
	case "lead.resolve":
		var p struct {
			Address string `json:"address"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil, reject("bad lead address")
		}
		id, err := st.ResolveLeadAddress(p.Address)
		return map[string]string{"session_id": id}, err
	}
	return nil, errOtherFrame
}
