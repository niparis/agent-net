package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type graphFake struct {
	method string
	params any
}

func (f *graphFake) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	f.method = method
	f.params = params
	if method == "charter_set" {
		return json.RawMessage(`{"ok":true,"warnings":["needs: too long/too detailed for a charter: keep it to names and pointers; put detail in AGENTS.md"]}`), nil
	}
	if method == "graph_get" {
		return json.RawMessage(`{"nodes":[{"name":"p","kind":"component","charter":{"purpose":"test"}}],"edges":[]}`), nil
	}
	if method == "node_settings_get" || method == "node_settings_set" {
		return json.RawMessage(`{"node":"p","overrides":{},"defaults":{"level":"mature","tests_before_merge":"suite-new-tests","merge_authority":"delegated","worker_sandbox":"sandboxed","deploy_rule":"ask"},"effective":{"level":"mature","tests_before_merge":"suite-new-tests","merge_authority":"delegated","worker_sandbox":"sandboxed","deploy_rule":"ask"}}`), nil
	}
	return json.RawMessage(`[]`), nil
}
func TestGraphCommands(t *testing.T) {
	cases := []struct {
		cmd    string
		args   []string
		method string
	}{
		{"charter", []string{"show", "p"}, "graph_get"}, {"charter", []string{"set", "p", "purpose", "hello", "world"}, "charter_set"}, {"charter", []string{"set", "p", "purpose"}, "charter_set"}, {"graph", nil, "graph_get"}, {"node", []string{"remove", "a"}, "node_remove"}, {"node", []string{"settings", "p"}, "node_settings_get"}, {"node", []string{"settings", "p", "merge_authority", "ask"}, "node_settings_set"}, {"edge", []string{"set", "a", "depends", "p"}, "edge_set"}, {"edge", []string{"remove", "a", "depends", "p"}, "edge_remove"},
	}
	for _, tc := range cases {
		t.Run(tc.cmd+"/"+tc.method, func(t *testing.T) {
			f := &graphFake{}
			if err := runGraphCommand(context.Background(), f, &bytes.Buffer{}, tc.cmd, tc.args); err != nil || f.method != tc.method {
				t.Fatalf("method %s err %v", f.method, err)
			}
		})
	}
}

func TestGraphNodeAddArchitectIsGone(t *testing.T) {
	for _, args := range [][]string{{"add-architect", "a"}, {"add", "a"}} {
		f := &graphFake{}
		err := runGraphCommand(context.Background(), f, &bytes.Buffer{}, "node", args)
		if err == nil || !strings.Contains(err.Error(), "node remove") {
			t.Fatalf("node %v: %v", args, err)
		}
		if f.method != "" {
			t.Fatalf("node %v called %s", args, f.method)
		}
	}
}

func TestCharterSetWarnsAboutDetailedValueAndStillSucceeds(t *testing.T) {
	f := &graphFake{}
	var out bytes.Buffer
	err := runGraphCommand(context.Background(), f, &out, "charter", []string{"set", "p", "needs", "Read", "/home/project/private/config"})
	if err != nil {
		t.Fatalf("charter set failed: %v", err)
	}
	if !strings.Contains(out.String(), "too long/too detailed for a charter: keep it to names and pointers; put detail in AGENTS.md") {
		t.Fatalf("charter set did not print the warning: %q", out.String())
	}
}

func TestMergerOwnerCLI(t *testing.T) {
	for _, args := range [][]string{{"set", "garden", "machine", "s_merger"}, {"clear", "garden", "machine"}} {
		f := &graphFake{}
		if err := runGraphCommand(context.Background(), f, &bytes.Buffer{}, "merger", args); err != nil {
			t.Fatal(err)
		}
		if f.method != "merger_set" {
			t.Fatalf("method=%q", f.method)
		}
	}
}

func TestMergerHelp(t *testing.T) {
	if !strings.Contains(usage, "merger") {
		t.Fatal("top-level help lacks merger")
	}
	err := runGraphCommand(context.Background(), &graphFake{}, &bytes.Buffer{}, "graph", []string{"invalid"})
	if err == nil || !strings.Contains(err.Error(), "merger") {
		t.Fatalf("graph usage lacks merger: %v", err)
	}
}

func TestGraphCommandsRejectRetiredHistory(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []string
	}{{"charter", []string{"history", "p"}}, {"graph", []string{"undo"}}} {
		f := &graphFake{}
		if err := runGraphCommand(context.Background(), f, &bytes.Buffer{}, tc.cmd, tc.args); err == nil || f.method != "" {
			t.Errorf("%s %v: method=%q err=%v", tc.cmd, tc.args, f.method, err)
		}
	}
}
