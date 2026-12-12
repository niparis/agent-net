package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestNodesInfoCarriesQuotas(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	node, _, err := s.CreateNode("mac", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeHello(node, "mac", "v1"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s}
	q := &protocol.Quotas{Providers: []protocol.QuotaProvider{{
		Provider: "claude",
		Windows:  []protocol.QuotaWindow{{ID: "seven_day", Label: "week", Kind: "weekly", PercentUsed: 59}},
	}}}
	g.usage.set(node, c.now(), protocol.UsageReport{Workers: testRoom(), Quotas: q})
	info, err := g.NodesInfo()
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Nodes) != 1 || info.Nodes[0].Quotas == nil {
		t.Fatalf("nodes info: %+v", info)
	}
	if got := info.Nodes[0].Quotas.Providers[0].Windows[0].PercentUsed; got != 59 {
		t.Errorf("percent %v", got)
	}
	// A stale report is not offered to agents.
	c.advance(protocol.UsageStaleSeconds*time.Second + time.Second)
	info, _ = g.NodesInfo()
	if len(info.Nodes) != 1 || info.Nodes[0].Quotas != nil {
		t.Errorf("stale quotas: %+v", info.Nodes[0].Quotas)
	}
}

func TestCleanQuotaError(t *testing.T) {
	t.Parallel()
	r := cleanUsage(protocol.UsageReport{QuotaError: strings.Repeat("x", 400)})
	if len(r.QuotaError) > 300 || r.QuotaError == "" {
		t.Fatalf("error length %d", len(r.QuotaError))
	}
}

func TestNodesInfoCarriesRecentWorkerFailures(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("mac", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetNodeHello(node, "mac", "v1"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetNodeHarnesses(node, []protocol.HarnessInfo{{Name: "codex", Models: []string{"model"}}}); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordWorkerRun(protocol.WorkerRun{NodeID: node, Harness: "codex", Model: "model", Outcome: protocol.OutcomeFailed, EndedAt: s.now().Unix()}); err != nil {
		t.Fatal(err)
	}
	info, err := (&Gateway{store: s}).NodesInfo()
	if err != nil || !info.Nodes[0].RecentModelFailures["codex"]["model"] {
		t.Fatalf("info: %+v %v", info, err)
	}
}

func TestCleanQuotaCopyIsBoundedAndCopied(t *testing.T) {
	t.Parallel()
	copy := &protocol.QuotaCopy{Version: strings.Repeat("v", 80), Dir: strings.Repeat("d", 400)}
	got := cleanQuotas(&protocol.Quotas{Copy: copy})
	if got.Copy == copy || len(got.Copy.Version) > 40 || len(got.Copy.Dir) > 300 {
		t.Fatalf("copy %+v", got.Copy)
	}
}
