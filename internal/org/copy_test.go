package org

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

type ownClone struct{ calls int }

func (c ownClone) Clone() ownClone { return ownClone{calls: c.calls + 1} }

func TestCopyOfUsesTheTypesClone(t *testing.T) {
	if got := CopyOf(ownClone{}); got.calls != 1 {
		t.Fatalf("Clone ran %d times, want 1", got.calls)
	}
}

// benchGraph is about the size of a large real network.
func benchGraph() protocol.Graph {
	g := protocol.Graph{}
	for i := range 300 {
		name := fmt.Sprintf("node%d", i)
		ref := protocol.GraphRef{Kind: "agent", ID: name}
		active := true
		g.Nodes = append(g.Nodes, protocol.Node{
			Active: &active, Ref: &ref, Owner: &ref, Lead: &ref,
			Place: &protocol.NodePlace{Repo: "repo"}, Name: name, Kind: "agent",
			Charter:     protocol.Charter{Purpose: "build things"},
			Settings:    map[string]string{"loop.every": "4h"},
			Loop:        &protocol.LoopView{Every: "4h"},
			Locations:   []protocol.GraphLocation{{Machine: "m", Path: "/w/" + name}},
			Sessions:    []protocol.GraphSession{{ID: "s_" + name}, {ID: "s2_" + name}},
			LeadSession: &protocol.GraphSession{ID: "s_" + name},
			Scopes:      []protocol.Scope{{Node: name, Kind: "reviews", Over: "all"}},
		})
		g.Edges = append(g.Edges, protocol.Edge{From: name, To: "repo", Kind: "depends", FromRef: &ref, ToRef: &ref})
	}
	return g
}

func benchSnapshot() settings.Snapshot {
	s := settings.Snapshot{Revision: 1, Recipe: settings.RecipeHash(), RepoAgents: map[string]string{}}
	for i := range 100 {
		name := fmt.Sprintf("repo%d", i)
		s.Values = append(s.Values, settings.Value{Key: "loop.every", Level: "repo", Scope: name, Value: json.RawMessage(`"4h"`)})
		s.DeliveryAssignments = append(s.DeliveryAssignments, settings.DeliveryAssignment{Project: name, Step: "review", Node: "n", Kind: "agent"})
		s.RepoAgents[name] = "agent"
	}
	return s
}

// reflectCopy is what CopyOf did for every type before it asked for Clone.
func reflectCopy[T any](v T) T {
	DeepCopyValue(reflect.ValueOf(&v).Elem())
	return v
}

func BenchmarkCopyOf(b *testing.B) {
	g, s := benchGraph(), benchSnapshot()
	for _, c := range []struct {
		name string
		run  func()
	}{
		{"graph/reflect", func() { reflectCopy(g) }},
		{"graph/CopyOf", func() { CopyOf(g) }},
		{"snapshot/reflect", func() { reflectCopy(s) }},
		{"snapshot/json", func() {
			raw, _ := json.Marshal(s)
			var out settings.Snapshot
			json.Unmarshal(raw, &out)
		}},
		{"snapshot/CopyOf", func() { CopyOf(s) }},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c.run()
			}
		})
	}
}
