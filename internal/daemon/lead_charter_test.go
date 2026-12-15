package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type leadCharterFixture struct {
	w           *workerNode
	g           *testGateway
	lead, other *localClient
	leadID      string
}

func newLeadCharterFixture(t *testing.T) leadCharterFixture {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	lead, leadID := helloPi(t, w.node, "charter-lead", "/w/charter-lead", true)
	other, _ := helloPi(t, w.node, "charter-other", "/w/charter-other", true)
	_, member := helloPi(t, w.node, "charter-member", "/w/charter-lead", true)
	if _, err := w.d.call(context.Background(), "hello", map[string]any{"hostname": "fixture", "version": "v0.4.145", "graph_refs": true}); err != nil {
		t.Fatal(err)
	}
	waitGraphCutover(t, g)
	w.cli.mustCall("agent_create", map[string]any{"name": "charter-member"})
	w.cli.mustCall("session_agent_set", map[string]any{"session_id": member, "agent": "charter-member"})
	return leadCharterFixture{w, g, lead, other, leadID}
}

func TestLeadCharterSetDirectReport(t *testing.T) {
	f := newLeadCharterFixture(t)
	start := time.Now()
	f.w.cli.mustCall("charter_set", map[string]any{"level": "agent", "node": "charter-member", "attr": "accepts", "value": "Before."})
	baseline := time.Since(start)
	start = time.Now()
	raw, err := f.lead.call("agent_charter_set", map[string]any{"node": "charter-member", "attr": "accepts", "value": "Review changes."})
	if err != nil {
		t.Fatalf("lead sets report charter: %v", err)
	}
	t.Logf("single-call timing: operator=%s lead=%s", baseline, time.Since(start))
	t.Logf("step set: call agent_charter_set; frame: %s; error: none", raw)
	ref := protocol.GraphRef{Kind: "agent", ID: "charter-member"}
	history, err := f.g.gw.Store().RefCharterHistory(ref, 10)
	if err != nil || len(history) < 1 || history[0].By != f.leadID || history[0].NewValue != "Review changes." {
		t.Fatalf("history: %+v, %v", history, err)
	}
	c, err := f.g.gw.Store().EffectiveCharter("", "charter-member")
	if err != nil || c.Accepts != "Review changes." {
		t.Fatalf("effective charter: %+v %v", c, err)
	}
	t.Logf("step read: read effective charter; frame: accepts=%q; error: none", c.Accepts)
	if err := f.g.gw.Store().GraphUndo(history[0].ID, "owner"); err != nil {
		t.Fatal(err)
	}
	c, err = f.g.gw.Store().EffectiveCharter("", "charter-member")
	if err != nil || c.Accepts != "Before." {
		t.Fatalf("after undo: %+v %v", c, err)
	}
	t.Logf("step undo: undo charter change; frame: accepts=%q; error: none", c.Accepts)
}

func TestLeadCharterRefusesNonLead(t *testing.T) {
	f := newLeadCharterFixture(t)
	_, err := f.other.call("agent_charter_set", map[string]any{"node": "charter-member", "attr": "accepts", "value": "Review changes."})
	if err == nil || !strings.Contains(err.Error(), "direct lead") {
		t.Fatalf("non-lead error = %v", err)
	}
	t.Logf("step refuse: non-lead calls agent_charter_set; frame: %s", err)
}

func TestLeadCharterRefusesOtherLevels(t *testing.T) {
	f := newLeadCharterFixture(t)
	for _, level := range []string{"repo", "global"} {
		_, err := f.lead.call("agent_charter_set", map[string]any{"level": level, "node": "charter-member", "attr": "rules", "value": "Rule."})
		if err == nil || !strings.Contains(err.Error(), "only agent charters") {
			t.Fatalf("%s error = %v", level, err)
		}
	}
}
