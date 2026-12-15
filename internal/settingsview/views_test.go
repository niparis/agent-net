package settingsview

import (
	"encoding/json"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"strings"
	"testing"
)

func TestViewsEffectiveValue(t *testing.T) {
	snap := settings.Snapshot{Revision: 7, Values: []settings.Value{{Key: "charter.autonomy_mode", Level: "repo", Scope: "repo", Value: json.RawMessage(`"wake"`)}}}
	rows, err := Views(snap, protocol.SettingsReadRequest{Key: "charter.autonomy_mode", Repo: "repo"}, true)
	if err != nil || len(rows) != 1 || string(rows[0].Value) != `"wake"` {
		t.Fatalf("views: %+v %v", rows, err)
	}
	if _, err = Views(snap, protocol.SettingsReadRequest{Key: "unknown"}, true); err == nil {
		t.Fatal("unknown setting accepted")
	}
	if _, err = Views(snap, protocol.SettingsReadRequest{Key: "delivery.merge_authority", Repo: "repo"}, true); err == nil {
		t.Fatal("cut setting accepted")
	}
}

func TestDeliveryPipelineViewShowsGraphOwners(t *testing.T) {
	snap := settings.Snapshot{Revision: 4, DeliveryPipelineCutover: true, DeliveryAssignments: []settings.DeliveryAssignment{{Project: "repo", Step: "review", Node: "reviewer", Kind: "reviews"}}}
	rows, err := Views(snap, protocol.SettingsReadRequest{Key: "delivery.pipeline", Repo: "repo"}, true)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pipeline view = %+v, %v", rows, err)
	}
	var p protocol.Pipeline
	if err := json.Unmarshal(rows[0].Value, &p); err != nil {
		t.Fatal(err)
	}
	step, _ := p.Find(protocol.StepRef{Step: protocol.StepReview})
	if step.Owner.Kind != protocol.OwnerNode || step.Owner.Node != "reviewer" || rows[0].Source == "" {
		t.Fatalf("pipeline owner = %+v, source %q", step.Owner, rows[0].Source)
	}
}

func TestViewsNamedTargetStructuredFields(t *testing.T) {
	snap := settings.Snapshot{Revision: 9, Values: []settings.Value{
		{Key: "charter.autonomy_mode", Level: "network", Scope: "network", Value: json.RawMessage(`"off"`)},
		{Key: "charter.autonomy_mode", Level: "repo", Scope: "shop", Value: json.RawMessage(`"wake"`)},
	}}
	target := &protocol.SettingsRef{Kind: "repo", ID: "shop", Name: "shop"}
	rows, err := ViewsWithTarget(snap, protocol.SettingsReadRequest{Key: "charter.autonomy_mode"}, true, settings.Where{}, target)
	if err != nil || len(rows) != 1 {
		t.Fatalf("views: %+v %v", rows, err)
	}
	row := rows[0]
	if string(row.Value) != `"wake"` {
		t.Fatalf("repo fields: %+v", row)
	}
	if row.Source != "repo shop" || row.SourceLevel != "repo" || row.SourceRef == nil || row.SourceRef.ID != "shop" || row.SourceLabel != "repo shop" {
		t.Fatalf("source fields: %+v", row)
	}
	if string(row.Explicit) != `"wake"` || row.ExplicitNote != "" {
		t.Fatalf("explicit here: %+v", row)
	}
	if row.Target == nil || row.Target.ID != "shop" || row.RecipeDigest != settings.RecipeHash() || row.ContextRevision != 9 {
		t.Fatalf("target and context: %+v", row)
	}

	snap.Values[0].Value = json.RawMessage(`"wake"`)
	snap.Values[1].Value = json.RawMessage(`"off"`)
	rows, err = ViewsWithTarget(snap, protocol.SettingsReadRequest{Key: "charter.autonomy_mode"}, true, settings.Where{}, target)
	if err != nil || len(rows) != 1 {
		t.Fatalf("override view: %+v %v", rows, err)
	}
	row = rows[0]
	if string(row.Value) != `"off"` || row.SourceLevel != "repo" || row.SourceRef == nil || row.SourceRef.ID != "shop" || row.SourceLabel != "repo shop" {
		t.Fatalf("override fields: %+v", row)
	}

	agent := &protocol.SettingsRef{Kind: "agent", ID: "reviewer", Name: "reviewer"}
	rows, err = ViewsWithTarget(settings.Snapshot{Revision: 3}, protocol.SettingsReadRequest{Key: "charter.autonomy_mode"}, true, settings.Where{}, agent)
	if err != nil || len(rows) != 1 {
		t.Fatalf("not-set fields: %+v %v", rows, err)
	}
	if row := rows[0]; row.ExplicitNote != "not set here" || row.SourceLevel != "recipe" || row.SourceLabel != "standard recipe" || row.Explicit != nil {
		t.Fatalf("not-set fields: %+v", row)
	}
}

func TestDeliveryPipelineViewIsFixedAndGraphOwned(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true,
		DeliveryAssignments: []settings.DeliveryAssignment{{Project: "repo", Step: protocol.StepMerge, Node: "merger", Kind: "merges"}}}
	rows, err := Views(snap, protocol.SettingsReadRequest{Key: "delivery.pipeline", Repo: "repo"}, true)
	if err != nil || len(rows) != 1 {
		t.Fatalf("view: %+v, %v", rows, err)
	}
	var p protocol.Pipeline
	if err := json.Unmarshal(rows[0].Value, &p); err != nil {
		t.Fatal(err)
	}
	merge, _ := p.Find(protocol.StepRef{Step: protocol.StepMerge})
	if len(merge.Requires) != 2 || merge.Requires[0].Step != protocol.StepAccept || merge.Requires[1].Step != protocol.StepTest || merge.Requires[1].Fields[protocol.FieldSuite] != protocol.FieldAny {
		t.Fatalf("merge requirements: %+v", merge.Requires)
	}
	if merge.Owner != (protocol.StepOwner{Kind: protocol.OwnerNode, Node: "merger"}) {
		t.Fatalf("merge owner: %+v", merge.Owner)
	}
	if !strings.Contains(rows[0].Source, "fixed pipeline") || !strings.Contains(rows[0].Source, "graph assignments") {
		t.Fatalf("pipeline source: %q", rows[0].Source)
	}
}

// The owner's own values are settings with history and undo, but they are not
// rows of a settings screen, for the owner or for anyone else.
func TestViewsLeaveOutInternalSettings(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{{Key: "owner.worker_floors", Level: "network", Scope: "network", Value: json.RawMessage(`{"floors":{}}`)}}}
	for _, owner := range []bool{true, false} {
		rows, err := Views(snap, protocol.SettingsReadRequest{}, owner)
		if err != nil || len(rows) == 0 {
			t.Fatalf("owner=%v: %d rows, %v", owner, len(rows), err)
		}
		for _, row := range rows {
			if strings.HasPrefix(row.Key, "owner.") {
				t.Errorf("owner=%v: the screen lists %s", owner, row.Key)
			}
		}
	}
}
