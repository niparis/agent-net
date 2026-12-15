package daemon

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// The CTO's agent_graph_read with root reads one subtree of the org tree,
// and each Agent row says whom it reports to; agent_sessions_find says it for
// a session. org-lead leads its Repo, so it reports to the CTO; org-member
// works in that Repo, so it reports to org-lead (decision 0205).
// Run with -v to see both answers.
func TestCTOGraphReadRootIsOneSubtree(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	sessions := map[string]string{}
	for _, name := range []string{"org-lead", "org-other"} {
		_, sessions[name] = helloPi(t, w.node, name, "/w/"+name, true)
	}
	_, sessions["org-member"] = helloPi(t, w.node, "org-member", "/w/org-lead", true)
	ctx := context.Background()
	if _, err := w.d.call(ctx, "hello", map[string]any{"hostname": "fixture", "version": "v0.4.145", "graph_refs": true}); err != nil {
		t.Fatal(err)
	}
	waitGraphCutover(t, g)
	w.cli.mustCall("agent_create", map[string]any{"name": "org-member"})
	w.cli.mustCall("session_agent_set", map[string]any{"session_id": sessions["org-member"], "agent": "org-member"})
	if err := w.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := w.d.runCTOToolRaw(ctx, "agent_graph_read", json.RawMessage(`{"root":"org-lead"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var out struct {
		Nodes []struct {
			Name      string `json:"name"`
			ReportsTo string `json:"reports_to"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	var got []string
	for _, n := range out.Nodes {
		got = append(got, n.Name+"<"+n.ReportsTo)
	}
	sort.Strings(got)
	if strings.Join(got, " ") != "org-lead<cto org-member<org-lead" {
		t.Fatalf("root org-lead read %v: %s", got, raw)
	}
	t.Logf("agent_graph_read {\"root\":\"org-lead\"}: %s", raw)

	res, err = w.d.runCTOToolRaw(ctx, "agent_sessions_find", json.RawMessage(`{"session":"`+sessions["org-member"]+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(res)
	var row struct {
		Items []struct {
			ReportsTo string `json:"reports_to"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &row); err != nil || len(row.Items) != 1 || row.Items[0].ReportsTo != "org-lead (lead session org-lead)" {
		t.Fatalf("agent_sessions_find: %s %v", raw, err)
	}
	t.Logf("agent_sessions_find org-member: %s", raw)
}
