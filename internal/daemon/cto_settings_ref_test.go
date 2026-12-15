package daemon

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A repo and an agent can share a name; agent ids are the agent names. A typed
// ref names one of them exactly, and a ref wins over a bare node name, as it
// does for charter_set.
func TestCTOSettingsSetByRefNamesTheExactNode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		ref       string // the ref kind: agent or repo
		withNode  bool   // also send the bare name, which the ref must beat
		wantAgent bool
	}{
		{name: "agent ref", ref: "agent", wantAgent: true},
		{name: "repo ref", ref: "repo", wantAgent: false},
		{name: "agent ref beside a node name", ref: "agent", withNode: true, wantAgent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := startGateway(t, t.TempDir(), "")
			n := startNodeCfg(t, g, nodeOpts{cmdline: "/usr/bin/pi"}, nil)
			agent, session := helloPi(t, n, "dup-session", "/w/dup", true)
			cli := cliClient(t, n)
			cli.mustCall("charter_set", map[string]any{"node": "dup", "attr": "purpose", "value": "Sells things."})
			agentID := agentIDOfSession(t, agent, session)

			refID := "dup"
			if tc.wantAgent {
				refID = agentID
			}
			args := map[string]any{
				"action":  "settings_set",
				"ref":     map[string]string{"kind": tc.ref, "id": refID},
				"setting": protocol.SettingLoopEvery,
				"value":   "1h",
			}
			if tc.withNode {
				args["node"] = "dup"
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			got, err := n.d.runCTOToolRaw(context.Background(), "graph_change", raw)
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var set protocol.NodeSettingsResult
			if err := json.Unmarshal(b, &set); err != nil {
				t.Fatalf("settings_set result %s: %v", b, err)
			}

			wantNode := "dup"
			if tc.wantAgent {
				wantNode = agentID
			}
			if set.Node != wantNode || set.Overrides[protocol.SettingLoopEvery] != "1h" {
				t.Fatalf("settings_set returned %+v, want %s with loop_every 1h", set, wantNode)
			}
			// The repo is readable by name. The agent shares its id with the
			// repo name, so only the returned result can show the agent side.
			if tc.wantAgent {
				if got := nodeOverride(t, cli, "dup", protocol.SettingLoopEvery); got != "" {
					t.Fatalf("repo loop_every = %q, want unchanged", got)
				}
			}
		})
	}
}

func agentIDOfSession(t *testing.T, agent *localClient, session string) string {
	t.Helper()
	var got struct {
		Agent protocol.AgentView `json:"agent"`
	}
	if err := json.Unmarshal(agent.mustCall("get", map[string]any{"session_id": session}), &got); err != nil {
		t.Fatal(err)
	}
	if got.Agent.AgentID == "" {
		t.Fatal("session has no agent id")
	}
	return got.Agent.AgentID
}

func nodeOverride(t *testing.T, cli *localClient, node, setting string) string {
	t.Helper()
	var settings protocol.NodeSettingsResult
	if err := json.Unmarshal(cli.mustCall("node_settings_get", map[string]any{"node": node}), &settings); err != nil {
		t.Fatal(err)
	}
	return settings.Overrides[setting]
}
