package org

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The coordinator: permission grants, broadcasts, the typed Graph gate, the
// tree self-check and the frame dispatch, each without a gateway.

// kvLog records log lines as "event key value ...".
type kvLog struct{ lines []string }

func (l *kvLog) add(event string, kv ...any) {
	l.lines = append(l.lines, strings.TrimSpace(event+" "+fmt.Sprintln(kv...)))
}

func (l *kvLog) events() []string {
	var out []string
	for _, line := range l.lines {
		out = append(out, strings.Fields(line)[0])
	}
	return out
}

func wantRejection(t *testing.T, err error, part string) {
	t.Helper()
	var rej Rejection
	if !errors.As(err, &rej) || !strings.Contains(err.Error(), part) {
		t.Fatalf("error = %v (%T), want a Rejection with %q", err, err, part)
	}
}

// ownerDeps answers the owner session "own" as an online owner on n1.
func ownerDeps() StoreDeps {
	return StoreDeps{Agent: func(id string) (protocol.AgentView, bool, error) {
		a := protocol.AgentView{SessionID: id, NodeID: "n1", Online: true}
		a.Harness = protocol.OwnerHarness
		return a, id == "own", nil
	}}
}

func TestPermissionsValidationRPCAndRefusals(t *testing.T) {
	if got := NormalizePermissionKind(" "); got != protocol.PermissionKindRules {
		t.Errorf("empty kind = %q", got)
	}
	if got := NormalizePermissionKind("nope"); got != "" {
		t.Errorf("unknown kind = %q", got)
	}
	rules, err := CleanPermissionRules([]string{" a ", "a", "b"})
	must(t, err)
	if !reflect.DeepEqual(rules, []string{"a", "b"}) {
		t.Errorf("rules = %v", rules)
	}
	_, err = CleanPermissionRules([]string{" "})
	wantRejection(t, err, "empty")
	paths, err := CleanTrustPaths([]string{"/a/b/", "/a/b", "~/c"})
	must(t, err)
	if !reflect.DeepEqual(paths, []string{"/a/b", "~/c"}) {
		t.Errorf("paths = %v", paths)
	}
	_, err = CleanTrustPaths([]string{"rel"})
	wantRejection(t, err, "absolute")
	if got := TrustTargets("n1", "host-1", []string{"/a/b"}); len(got) != 1 || got[0].Name != "b" || got[0].NodeID != "n1" {
		t.Errorf("targets = %+v", got)
	}
	failed := protocol.PermissionApplyResult{Status: "failed", Error: "boom", Target: protocol.PermissionTarget{Name: "r", NodeID: "n1", Path: "/p"}}
	if got := PermissionGrantStatus([]protocol.PermissionApplyResult{failed}); got != "failed" {
		t.Errorf("status = %q", got)
	}
	if got := PermissionResultLine(failed); got != "r on n1 (/p): failed: boom" {
		t.Errorf("line = %q", got)
	}

	var rpcs []string
	var sources []string
	storeLog, coordLog := &kvLog{}, &kvLog{}
	asked := map[string]bool{}
	s := newTestStore(t, StoreDeps{
		Logf: storeLog.add,
		RegisteredProjects: func(name string) ([]protocol.ProjectView, error) {
			if name == "unknown" {
				return nil, nil
			}
			p := protocol.ProjectView{NodeID: "node-" + name, Path: "/code/" + name}
			p.Name = name
			return []protocol.ProjectView{p}, nil
		},
		Hostname: func(id string) string { return "host-of-" + id },
		SendToCTO: func(sender, source, body string) (string, bool, error) {
			first := !asked[source]
			asked[source] = true
			sources = append(sources, source)
			return "m1", first, nil
		},
	})
	c := NewCoordinator(s, CoordDeps{
		LogLine: coordLog.add,
		CallNode: func(_ context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
			rpcs = append(rpcs, nodeID+" "+typ)
			switch nodeID {
			case "node-off":
				return nil, ErrNodeOffline
			case "node-junk":
				return json.RawMessage(`[`), nil
			}
			return json.RawMessage(`{"status":"applied"}`), nil
		},
	})
	apply := func(verified bool, words, kind string, targets ...string) (protocol.PermissionGrant, error) {
		return c.OwnerApplyPermission(context.Background(), protocol.PermissionOwnerApplyFrame{
			Request:       protocol.PermissionOwnerApplyRequest{Kind: kind, Rules: []string{"Bash(ls:*)"}, Targets: targets, OwnerWords: words},
			WordsVerified: verified, By: "cto",
		})
	}
	_, err = apply(true, " ", "", "ok")
	wantRejection(t, err, "owner_words is required")
	_, err = apply(false, "yes", "", "ok")
	wantRejection(t, err, "not verified")
	_, err = apply(true, "yes", "nope", "ok")
	wantRejection(t, err, "kind must be")
	_, err = apply(true, "yes", "", "ok", "unknown")
	wantRejection(t, err, `"unknown"`)
	if len(rpcs) != 0 || len(coordLog.lines) != 0 || len(storeLog.lines) != 0 {
		t.Fatalf("a refused grant made calls %v, logs %v %v", rpcs, coordLog.lines, storeLog.lines)
	}

	grant, err := apply(true, "yes do it", "", "ok", "off", "junk")
	must(t, err)
	if grant.Status != "partial" || grant.By != "cto" {
		t.Fatalf("grant = %+v", grant)
	}
	var got []string
	for _, r := range grant.Results {
		got = append(got, r.Status+" "+r.Error)
	}
	want := []string{"applied ", "failed machine is offline", "failed the machine answered without a result"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("results = %q, want %q", got, want)
	}
	if len(rpcs) != 3 || rpcs[0] != "node-ok "+protocol.FramePermissionApply {
		t.Errorf("rpcs = %v", rpcs)
	}
	if !reflect.DeepEqual(coordLog.events(), []string{"permission.apply", "permission.apply", "permission.apply"}) {
		t.Errorf("coordinator log = %v", coordLog.lines)
	}
	if !reflect.DeepEqual(storeLog.events(), []string{"permission.grant"}) || !strings.Contains(storeLog.lines[0], `Owner's words: "yes do it"`) {
		t.Errorf("store log = %v", storeLog.lines)
	}
	for targets, status := range map[string]string{"ok": "applied", "off": "failed"} {
		grant, err = apply(true, "yes", "", targets)
		must(t, err)
		if grant.Status != status {
			t.Errorf("status for %s = %q, want %q", targets, grant.Status, status)
		}
	}

	coordLog.lines = nil
	c.RaiseTrustAsk("", "n1", "", "/tmp/forge", "forge", "", nil)
	c.RaiseTrustAsk("", "n1", "", "/tmp/forge", "forge", "", nil)
	if !reflect.DeepEqual(sources, []string{"trust:n1:/tmp/forge", "trust:n1:/tmp/forge"}) {
		t.Errorf("sources = %v", sources)
	}
	if !reflect.DeepEqual(coordLog.events(), []string{"permission.trust_ask"}) {
		t.Errorf("trust ask log = %v", coordLog.lines)
	}
	_, err = s.RaiseTrustAsk("", "n1", "", "rel", "", "", nil)
	wantRejection(t, err, "absolute")
}

func TestOwnerAuthority(t *testing.T) {
	for actor, ok := range map[string]bool{"owner": true, "cto": true, protocol.CTOOwnerWordsActor: true, "": false, "bot": false} {
		if ValidChangeActor(actor) != ok {
			t.Errorf("ValidChangeActor(%q) = %v", actor, !ok)
		}
	}
	views := map[string]protocol.AgentView{}
	view := func(id, node, harness string, online bool) {
		a := protocol.AgentView{SessionID: id, NodeID: node, Online: online}
		a.Harness = harness
		views[id] = a
	}
	view("own", "n1", protocol.OwnerHarness, true)
	view("away", "n2", protocol.OwnerHarness, true)
	view("agent", "n1", "claude", true)
	view("off", "n1", protocol.OwnerHarness, false)
	s := newTestStore(t, StoreDeps{Agent: func(id string) (protocol.AgentView, bool, error) {
		a, ok := views[id]
		return a, ok, nil
	}})
	c := NewCoordinator(s, CoordDeps{})
	for id, ok := range map[string]bool{"own": true, "away": false, "agent": false, "off": false, "none": false, "": false} {
		if c.ValidToolOwner("n1", id) != ok {
			t.Errorf("ValidToolOwner(%q) = %v", id, !ok)
		}
	}
	if NewCoordinator(nil, CoordDeps{}).ValidToolOwner("n1", "own") {
		t.Error("a coordinator with no store accepted an owner")
	}
}

func TestCharterNotifyBroadcastAndShutdown(t *testing.T) {
	var ids []string
	var tried []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopAfter := 0
	// A nil store proves the broadcast reads nothing from the database.
	c := NewCoordinator(nil, CoordDeps{
		ConnectedNodes: func() []string { return []string{"a", "bad", "c"} },
		WriteNode: func(wctx context.Context, nodeID string, frame []byte) error {
			tried = append(tried, nodeID)
			if d, ok := wctx.Deadline(); !ok || time.Until(d) > 10*time.Second {
				t.Errorf("write deadline = %v %v, want within 10s", d, ok)
			}
			var h protocol.Header
			must(t, json.Unmarshal(frame, &h))
			if h.Type != protocol.FrameCharterChanged {
				t.Errorf("frame type = %q", h.Type)
			}
			ids = append(ids, h.ID)
			if len(tried) == stopAfter {
				cancel()
			}
			if nodeID == "bad" {
				return ErrNodeOffline
			}
			return nil
		},
	})
	c.CharterChanged(ctx)
	if !reflect.DeepEqual(tried, []string{"a", "bad", "c"}) {
		t.Fatalf("tried = %v", tried)
	}
	if ids[0] == ids[1] || ids[1] == ids[2] || ids[0] == ids[2] {
		t.Errorf("frame ids repeat: %v", ids)
	}
	tried, stopAfter = nil, 1
	c.CharterChanged(ctx)
	if !reflect.DeepEqual(tried, []string{"a"}) {
		t.Errorf("tried after cancel = %v, want only a", tried)
	}
}

func TestGraphRefsGateGraphViewGraphReadAndRelation(t *testing.T) {
	s := newTestStore(t, StoreDeps{IsReleaseVersion: func(v string) bool { return v == "v1.0.0" }})
	addNode(t, s)
	insertProject(t, s, "alpha")
	for version, want := range map[string]bool{"v1.0.0": true, "dev": false} {
		must(t, s.SetNodeGraphRefs("n1", version, true))
		var got bool
		must(t, s.db.QueryRow(`SELECT graph_refs_supported FROM nodes WHERE id='n1'`).Scan(&got))
		if got != want {
			t.Errorf("supported for %s = %v", version, got)
		}
	}
	c := NewCoordinator(s, CoordDeps{})
	must(t, s.GraphFrameAllowed(false, "graph.get"))

	_, err := c.HandleGraphView([]byte(`{`))
	wantRejection(t, err, "bad query.graph")
	_, err = c.HandleGraphRead([]byte(`{`))
	wantRejection(t, err, "bad graph.read")
	got, err := c.HandleGraphRead([]byte(`{"project":"alpha"}`))
	must(t, err)
	if nodes := got.(protocol.GraphGot).Graph.Nodes; len(nodes) != 1 || nodes[0].Name != "alpha" {
		t.Errorf("graph.read nodes = %+v", nodes)
	}
	view, err := c.HandleGraphView([]byte(`{"project":"nope","auto_typed":true}`))
	must(t, err)
	if nodes := view.(protocol.GraphView).Nodes; len(nodes) != 0 {
		t.Errorf("legacy view of an unknown project = %+v", nodes)
	}

	must(t, c.EnableTypedGraph())
	// The typed projection ignores the project name.
	view, err = c.HandleGraphView([]byte(`{"project":"nope","auto_typed":true}`))
	must(t, err)
	if len(view.(protocol.GraphView).Nodes) == 0 {
		t.Error("auto_typed did not take the typed path after the cutover")
	}

	if rel := c.RelationForDelivery(protocol.Message{Type: protocol.TypeRequest, From: "s1", To: "s2"}); rel != "" {
		t.Errorf("relation of unknown sessions = %q", rel)
	}
	must(t, s.db.(interface{ Close() error }).Close())
	for _, typ := range []string{"hello", "msg.send"} {
		must(t, s.GraphFrameAllowed(false, typ))
	}
	for _, typ := range []string{"graph.get", "charter.set", "lead.set", "repo.create"} {
		wantRejection(t, s.GraphFrameAllowed(false, typ), "upgrade required")
		must(t, s.GraphFrameAllowed(true, typ))
	}
	for _, typ := range []string{protocol.TypeReply, protocol.TypeNotification} {
		if rel := c.RelationForDelivery(protocol.Message{Type: typ, From: "s1", To: "s2"}); rel != "" {
			t.Errorf("relation of a %s = %q", typ, rel)
		}
	}
}

func TestRunTreeCheckStopsOnContextAndDone(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	must(t, s.db.(interface{ Close() error }).Close())
	for _, stop := range []string{"context", "done"} {
		passes := make(chan string, 1)
		var errs []string
		done := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		c := NewCoordinator(s, CoordDeps{
			Done: func() <-chan struct{} { return done },
			StartLoop: func(name string) func() {
				return func() {
					select {
					case passes <- name:
					default:
					}
				}
			},
			LogLine: func(event string, kv ...any) { errs = append(errs, fmt.Sprint(append([]any{event}, kv...)...)) },
		})
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			c.runTreeCheckEvery(ctx, 5*time.Millisecond)
		}()
		select {
		case name := <-passes:
			if name != "tree_check" {
				t.Errorf("loop name = %q", name)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no pass")
		}
		if stop == "context" {
			cancel()
		} else {
			close(done)
		}
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatalf("still running after %s ended", stop)
		}
		cancel()
		if len(errs) == 0 || !strings.Contains(errs[0], "tree check") {
			t.Errorf("errors = %v, want the failed pass logged", errs)
		}
	}
}

func TestDispatchRoutingUnknownArgsAndRejections(t *testing.T) {
	p, err := DecodeOperator[protocol.GraphNodeRequest]([]byte(`{"id":"1","type":"node.add","via":"x","by":"cto","name":"a"}`))
	must(t, err)
	if p.Name != "a" {
		t.Errorf("name = %q", p.Name)
	}
	_, err = DecodeOperator[protocol.GraphNodeRequest]([]byte(`{"type":"node.add","dry_run":true}`))
	wantRejection(t, err, `unknown argument "dry_run" for node_add; known: name`)
	for raw, want := range map[string]string{`{}`: "owner", `{`: "owner", `{"by":"cto"}`: "cto"} {
		if got := GraphActor(json.RawMessage(raw)); got != want {
			t.Errorf("GraphActor(%s) = %q, want %q", raw, got, want)
		}
	}

	s := newTestStore(t, ownerDeps())
	insertProject(t, s, "alpha")
	insertProject(t, s, "beta")
	dispatched := 0
	c := NewCoordinator(s, CoordDeps{DispatchStepTasks: func(context.Context) { dispatched++ }})
	call := func(typ, args string) (any, error) {
		t.Helper()
		raw := `{"id":"1","type":"` + typ + `"`
		if args != "" {
			raw += "," + args
		}
		data, ok, err := c.Dispatch(context.Background(), "n1", typ, []byte(raw+"}"))
		if !ok {
			t.Fatalf("%s was not handled", typ)
		}
		return data, err
	}
	if _, ok, err := c.Dispatch(context.Background(), "n1", "msg.send", []byte(`{}`)); ok || err != nil {
		t.Errorf("msg.send: ok=%v err=%v, want it left to the gateway", ok, err)
	}
	for _, typ := range []string{"lead.set", "scope.set", "scope.remove", protocol.FramePermissionOwnerApply} {
		_, err = call(typ, `"owner":"stranger"`)
		wantRejection(t, err, "owner authority required")
	}
	for typ, want := range map[string]string{
		"node.add": "bad node request", "charter.history": "bad charter.history", "node.settings.get": "bad node.settings.get",
		"node.settings.set": "bad node.settings.set", protocol.FramePermissionTrustAsk: "bad permission.trust_ask",
		"repo.create": "typed Graph cutover",
	} {
		_, err = call(typ, "")
		wantRejection(t, err, want)
	}
	_, err = call("node.settings.set", `"node":"alpha","setting":"`+protocol.SettingAutonomy+`","value":"off","by":"someone"`)
	wantRejection(t, err, "invalid settings actor")

	edge := `"from":"alpha","to":"beta","kind":"depends","rule":"ask"`
	_, err = call("edge.validate", edge)
	must(t, err)
	history, err := s.EdgeHistory("alpha", 10)
	must(t, err)
	if len(history) != 0 || dispatched != 0 {
		t.Errorf("edge.validate kept %v and dispatched %d times", history, dispatched)
	}
	_, err = call("edge.set", edge)
	must(t, err)
	_, err = call("edge.remove", edge)
	must(t, err)
	got, err := call("charter.set", `"node":"alpha","attr":"maturity","value":"growing"`)
	must(t, err)
	if !got.(protocol.CharterSetResult).OK {
		t.Errorf("charter.set = %+v", got)
	}
	_, err = call("node.settings.set", `"node":"alpha","setting":"`+protocol.SettingAutonomy+`","value":"off"`)
	must(t, err)
	_, err = call("graph.undo", `"history_id":0`)
	must(t, err)
	if dispatched != 5 {
		t.Errorf("step tasks dispatched %d times, want 5", dispatched)
	}
}
