package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/mcpserver"
)

// TestCTOOpsPrunedProofScenario shows what the CTO sees after Wave 5C-1: the
// rare-op list no longer carries the operations a first-class tool covers, a
// cto_op call to one is refused, and the first-class tools are still offered.
// Set AGENT_NET_PROOF_DIR to keep the frames.
func TestCTOOpsPrunedProofScenario(t *testing.T) {
	duplicates := strings.Fields("nodes list projects workers graph_get graph_view settings_owner_read protected_providers_get node_settings_get edge_set sessions_archive session_stop session_resume")

	groups := ctoOpsCatalog("")
	count := 0
	var body strings.Builder
	for _, group := range groups {
		fmt.Fprintf(&body, "\n%s (%d)\n", group.Name, len(group.Ops))
		for _, op := range group.Ops {
			fmt.Fprintf(&body, "  %s\n", op.Name)
		}
		count += len(group.Ops)
	}
	ops := fmt.Sprintf("cto_ops_list: %d ops in %d groups\n%s", count, len(groups), body.String())

	var refused strings.Builder
	for _, name := range duplicates {
		raw := json.RawMessage(`{"method":"` + name + `","args":{}}`)
		_, _, _, err := ctoOpCall(raw)
		if err == nil {
			t.Fatalf("cto_op still runs the duplicate %s", name)
		}
		if _, ok := mcpserver.CTOOpByName(name); ok {
			t.Fatalf("cto_ops_list still names the duplicate %s", name)
		}
		fmt.Fprintf(&refused, "%v\n", err)
	}

	wanted := strings.Fields("agent_graph_read agent_machines_find agent_projects_find agent_protected_providers_get agent_sessions_find agent_settings_read agent_workers_find graph_change session_change sessions_archive")
	sort.Strings(wanted)
	offered := ctoToolNames(t)
	var tools strings.Builder
	for _, name := range wanted {
		if !offered[name] {
			t.Fatalf("the CTO does not offer %s", name)
		}
		fmt.Fprintf(&tools, "%s\n", name)
	}

	dir := os.Getenv("AGENT_NET_PROOF_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct{ name, step, action, expected, frame string }{
		{"list", "ask the CTO for its rare operations", "call cto_ops_list with no filter", fmt.Sprintf("%d ops in %d groups, and none of the %d duplicates", count, len(groups), len(duplicates)), ops},
		{"refused", "call a pruned duplicate through cto_op", "call cto_op with each removed method", "every call is refused as an unknown cto_op and nothing runs", refused.String()},
		{"tools", "use the first-class tools instead", "read the CTO tool list", "the tools that cover every removed op are offered", tools.String()},
	} {
		capture := fmt.Sprintf("build: %s\nstep: %s\naction: %s\nexpected: %s\nerrors: none\n\n%s\n",
			os.Getenv("AGENT_NET_PROOF_BUILD"), f.step, f.action, f.expected, f.frame)
		if err := os.WriteFile(filepath.Join(dir, "cto-ops-pruned-"+f.name+".txt"), []byte(capture), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// ctoToolNames reads the tool names one CTO server offers.
func ctoToolNames(t *testing.T) map[string]bool {
	t.Helper()
	ctx := context.Background()
	a, b := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewCTO(nil, "proof").Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "proof"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, tool := range listed.Tools {
		out[tool.Name] = true
	}
	return out
}
