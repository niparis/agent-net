package settingsview

import (
	"encoding/json"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"strings"
	"testing"
)

func TestViewsEffectiveValueAndHistory(t *testing.T) {
	snap := settings.Snapshot{Revision: 7, Values: []settings.Value{{Key: "delivery.pipeline.merge.approver", Level: "repo", Scope: "repo", Value: json.RawMessage(`"owner"`)}}}
	history := []protocol.SettingsHistory{{Key: "delivery.pipeline.merge.approver", Level: "repo", Scope: "repo", Actor: "owner"}}
	rows, err := Views(snap, history, protocol.SettingsReadRequest{Key: "delivery.pipeline.merge.approver", Repo: "repo"}, true)
	if err != nil || len(rows) != 1 || string(rows[0].Value) != `"owner"` || rows[0].Actor != "owner" || len(rows[0].History) != 1 {
		t.Fatalf("views: %+v %v", rows, err)
	}
	if _, err = Views(snap, nil, protocol.SettingsReadRequest{Key: "unknown"}, true); err == nil {
		t.Fatal("unknown setting accepted")
	}
	if _, err = Views(snap, nil, protocol.SettingsReadRequest{Key: "delivery.merge_authority", Repo: "repo"}, true); err == nil {
		t.Fatal("cut setting accepted")
	}
}

func TestDeliveryPipelineViewShowsGraphOwners(t *testing.T) {
	snap := settings.Snapshot{Revision: 4, DeliveryPipelineCutover: true, DeliveryAssignments: []settings.DeliveryAssignment{{Project: "repo", Step: "review", Node: "reviewer", Kind: "reviews"}}}
	rows, err := Views(snap, nil, protocol.SettingsReadRequest{Key: "delivery.pipeline", Repo: "repo"}, true)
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

func TestDeliveryPipelineViewIncludesReviewSources(t *testing.T) {
	for _, tc := range []struct{ key, value string }{{"delivery.pipeline.review.required_from", `"normal"`}, {"delivery.pipeline.review.independent", `"session"`}, {"delivery.pipeline.review.requires", `["accept"]`}} {
		t.Run(tc.key, func(t *testing.T) {
			snap := settings.Snapshot{DeliveryPipelineCutover: true, Values: []settings.Value{{Key: tc.key, Level: "repo", Scope: "repo", Value: json.RawMessage(tc.value)}}}
			rows, err := Views(snap, nil, protocol.SettingsReadRequest{Key: "delivery.pipeline", Repo: "repo"}, true)
			if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Source, "repo") {
				t.Fatalf("source: %+v, %v", rows, err)
			}
		})
	}
}

func TestViewsNamedTargetStructuredFields(t *testing.T) {
	snap := settings.Snapshot{Revision: 9, Values: []settings.Value{
		{Key: "delivery.pipeline.review.independent", Level: "network", Scope: "network", Value: json.RawMessage(`"none"`)},
		{Key: "delivery.pipeline.review.independent", Level: "repo", Scope: "shop", Value: json.RawMessage(`"family"`)},
	}}
	target := &protocol.SettingsRef{Kind: "repo", ID: "shop", Name: "shop", Token: "token"}
	rows, err := ViewsWithTarget(snap, nil, protocol.SettingsReadRequest{Key: "delivery.pipeline.review.independent"}, true, settings.Where{}, target)
	if err != nil || len(rows) != 1 {
		t.Fatalf("views: %+v %v", rows, err)
	}
	row := rows[0]
	if string(row.Value) != `"family"` || row.Raised {
		t.Fatalf("repo fields: %+v", row)
	}
	if row.Source != "repo shop" || row.SourceLevel != "repo" || row.SourceRef == nil || row.SourceRef.ID != "shop" || row.SourceLabel != "repo shop" {
		t.Fatalf("source fields: %+v", row)
	}
	if string(row.Explicit) != `"family"` || row.ExplicitNote != "" {
		t.Fatalf("explicit here: %+v", row)
	}
	if row.Target == nil || row.Target.ID != "shop" || row.RecipeDigest != settings.RecipeHash() || row.ContextRevision != 9 {
		t.Fatalf("target and context: %+v", row)
	}

	snap.Values[0].Value = json.RawMessage(`"family"`)
	snap.Values[1].Value = json.RawMessage(`"session"`)
	rows, err = ViewsWithTarget(snap, nil, protocol.SettingsReadRequest{Key: "delivery.pipeline.review.independent"}, true, settings.Where{}, target)
	if err != nil || len(rows) != 1 {
		t.Fatalf("raised view: %+v %v", rows, err)
	}
	row = rows[0]
	if string(row.Value) != `"family"` || !row.Raised || string(row.Bound) != `"family"` || row.SourceLevel != "network" || row.SourceRef == nil || row.SourceRef.ID != "network" || row.SourceLabel != "network" {
		t.Fatalf("raised fields: %+v", row)
	}

	agent := &protocol.SettingsRef{Kind: "agent", ID: "reviewer", Name: "reviewer", Token: "agent-token"}
	rows, err = ViewsWithTarget(settings.Snapshot{Revision: 3}, nil, protocol.SettingsReadRequest{Key: "delivery.pipeline.review.independent"}, true, settings.Where{}, agent)
	if err != nil || len(rows) != 1 {
		t.Fatalf("not-set fields: %+v %v", rows, err)
	}
	if row := rows[0]; row.ExplicitNote != "not set here" || row.SourceLevel != "recipe" || row.SourceLabel != "standard recipe" || row.Explicit != nil {
		t.Fatalf("not-set fields: %+v", row)
	}
}

func TestDeliveryPipelineViewRequiresSuiteAndNewTests(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true, Values: []settings.Value{{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "repo", Value: json.RawMessage(`["accept","review","test:suite","test:tests_added"]`)}}}
	rows, err := Views(snap, nil, protocol.SettingsReadRequest{Key: "delivery.pipeline", Repo: "repo"}, true)
	if err != nil || len(rows) != 1 {
		t.Fatalf("view: %+v, %v", rows, err)
	}
	var p protocol.Pipeline
	if err := json.Unmarshal(rows[0].Value, &p); err != nil {
		t.Fatal(err)
	}
	step, _ := p.Find(protocol.StepRef{Step: protocol.StepMerge})
	for _, req := range step.Requires {
		if req.Step == protocol.StepTest && req.Fields[protocol.FieldSuite] == protocol.FieldAny && req.Fields[protocol.FieldTestsAdded] == protocol.FieldYes {
			return
		}
	}
	t.Fatalf("view dropped test requirement: %+v", step.Requires)
}

// The owner's own values are settings with history and undo, but they are not
// rows of a settings screen, for the owner or for anyone else.
func TestViewsLeaveOutInternalSettings(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{{Key: "owner.worker_floors", Level: "network", Scope: "network", Value: json.RawMessage(`{"floors":{}}`)}}}
	for _, owner := range []bool{true, false} {
		rows, err := Views(snap, nil, protocol.SettingsReadRequest{}, owner)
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
