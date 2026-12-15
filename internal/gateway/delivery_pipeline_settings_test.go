package gateway

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func TestDeliveryShorthandWritesPipelineRule(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	change := SettingsChange{Key: "delivery.tests_before_merge", Level: "repo", Scope: "demo", Value: json.RawMessage(`"suite-new-tests"`)}
	_, err := r.s.WriteSettings([]SettingsChange{change}, "owner", "test")
	if err != nil {
		t.Fatal(err)
	}
	var value string
	if err := r.s.db.QueryRow(`SELECT value FROM setting_values WHERE key='delivery.pipeline.merge.requires' AND level='repo' AND scope='demo'`).Scan(&value); err != nil || value != `["accept","test:suite","test:tests_added"]` {
		t.Fatalf("canonical rule = %q, %v", value, err)
	}
	var count int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM setting_values WHERE key='delivery.tests_before_merge' AND level='repo' AND scope='demo'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("shorthand stored as a second rule: %d, %v", count, err)
	}
	snap, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	e, err := snap.Resolve(change.Key, settings.Where{Repo: "demo"})
	if err != nil || string(e.Value) != `"suite-new-tests"` {
		t.Fatalf("shorthand read = %s, %v", e.Value, err)
	}
}

func TestDeliveryPipelineUsesCustomMergeRequirements(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	change := SettingsChange{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review:findings_open=0","test:suite"]`)}
	if _, err := r.s.WriteSettings([]SettingsChange{change}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	p, err := r.s.deliveryPipeline("demo")
	if err != nil {
		t.Fatal(err)
	}
	if tests, _, _ := p.Shorthand(); tests != protocol.ShorthandCustom {
		t.Fatalf("pipeline shorthand = %q", tests)
	}
}

func TestDeliveryGraphOwnerUpdatesSettingsSnapshot(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	before, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetEdge(protocol.Edge{From: "reviewer", To: "demo", Kind: "reviews"}, "owner"); err != nil {
		t.Fatal(err)
	}
	after, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision <= before.Revision || len(after.DeliveryAssignments) == 0 {
		t.Fatalf("assignment snapshot revision %d -> %d, assignments %+v", before.Revision, after.Revision, after.DeliveryAssignments)
	}
}
