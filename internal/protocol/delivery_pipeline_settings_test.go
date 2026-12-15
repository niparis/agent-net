package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

// Every repo runs the one fixed pipeline. A stored row for the removed merge
// requirements setting changes nothing, and graph assignments name the owners.
func TestPipelineIsFixedWithGraphAssignments(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true,
		Values: []settings.Value{
			{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review:findings_open=0","test:suite","test:tests_added"]`)},
		},
		DeliveryAssignments: []settings.DeliveryAssignment{
			{Project: "demo", Step: StepMerge, Node: "merger", Kind: "merges"},
			{Project: "demo", Step: StepReview, Node: "reviewer", Kind: "reviews"},
		},
	}
	p, err := PipelineFromSettings(snap, "demo")
	if err != nil {
		t.Fatal(err)
	}
	merge, _ := p.Find(StepRef{Step: StepMerge})
	if len(merge.Requires) != 2 || merge.Requires[0].Step != StepAccept || merge.Requires[1].Step != StepTest || merge.Requires[1].Fields[FieldSuite] != FieldAny || len(merge.Requires[1].Fields) != 1 {
		t.Fatalf("merge requirements: %+v", merge.Requires)
	}
	if merge.Owner != (StepOwner{Kind: OwnerNode, Node: "merger"}) {
		t.Fatalf("merge owner: %+v", merge.Owner)
	}
	review, _ := p.Find(StepRef{Step: StepReview})
	if review.Owner != (StepOwner{Kind: OwnerNode, Node: "reviewer"}) {
		t.Fatalf("review owner: %+v", review.Owner)
	}
}

func TestWorkerNoticeNamesAssignedMergeOwner(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true, DeliveryAssignments: []settings.DeliveryAssignment{{Project: "demo", Step: StepMerge, Node: "merger", Kind: "merges"}}}
	notice := FormatWorkerNoticeWithSettings(WorkerNotice{Project: "demo"}, "done", snap)
	if !strings.Contains(notice, "merge step") || !strings.Contains(notice, "merger") {
		t.Fatalf("notice does not name merge owner: %s", notice)
	}
}

func TestWorkerNoticeTellsCallerToReportAccept(t *testing.T) {
	caller := settings.Snapshot{DeliveryPipelineCutover: true}
	notice := FormatWorkerNoticeWithSettings(WorkerNotice{Project: "demo", Change: "ch_x", Worktree: "/w"}, "done", caller)
	want := "Report the accept step of ch_x when it is yours: agent_step_report change=ch_x step=accept result=pass commit=<head>, or result=close with a one-line reason if nothing will be merged. A merger's change is accepted by its lead or a named reviewer."
	if !strings.Contains(notice, want) {
		t.Fatalf("notice does not tell the caller to report accept: %s", notice)
	}
	if strings.Contains(notice, "You own the accept step") {
		t.Fatalf("notice claims the caller owns accept, which is wrong for a merger: %s", notice)
	}
	// The accept line sits in the checklist, which ends the notice.
	if last := notice[strings.LastIndex(notice, "\n")+1:]; last != want {
		t.Fatalf("the notice does not end with the accept line: %s", notice)
	}
	if strings.Contains(notice, "agent_learn") || strings.Contains(notice, FrictionReportLine) {
		t.Fatalf("the checklist still carries a line a caller does not act on: %s", notice)
	}
	if strings.Index(notice, want) < strings.Index(notice, ChecklistMarker) {
		t.Fatalf("the accept line is above the checklist: %s", notice)
	}
	assigned := settings.Snapshot{DeliveryPipelineCutover: true, DeliveryAssignments: []settings.DeliveryAssignment{{Project: "demo", Step: StepAccept, Node: "reviewer", Kind: "accepts"}}}
	if notice := FormatWorkerNoticeWithSettings(WorkerNotice{Project: "demo", Change: "ch_x", Worktree: "/w"}, "done", assigned); strings.Contains(notice, "Report the accept step") {
		t.Fatalf("notice tells the caller to report a step that another node owns: %s", notice)
	}
	merger := settings.Snapshot{DeliveryPipelineCutover: true, DeliveryAssignments: []settings.DeliveryAssignment{{Project: "demo", Step: StepAccept, Node: "@merger", Kind: "accepts"}}}
	if notice := FormatWorkerNoticeWithSettings(WorkerNotice{Project: "demo", Change: "ch_x", Worktree: "/w"}, "done", merger); strings.Contains(notice, "Report the accept step") {
		t.Fatalf("notice tells the caller to report a merger step: %s", notice)
	}
	if notice := FormatWorkerNoticeWithSettings(WorkerNotice{Project: "demo", Worktree: "/w"}, "done", caller); strings.Contains(notice, "Report the accept step") {
		t.Fatalf("notice names a change that was not recorded: %s", notice)
	}
}

// Wave 4A-2a: a pipeline has no risk threshold, and a value an older settings
// snapshot holds for the removed key changes nothing.
func TestPipelineCarriesNoRequiredRisk(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true, Values: []settings.Value{
		{Key: "delivery.pipeline.review.required_risk", Level: "network", Scope: "network", Value: json.RawMessage(`1`)},
	}}
	p, err := PipelineFromSettings(snap, "demo")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "required_risk") || strings.Contains(string(raw), "required_from") {
		t.Fatalf("pipeline carries required_risk or required_from: %s", raw)
	}
}

func TestPipelineSettingsAfterMergeTestOwner(t *testing.T) {
	merger := settings.DeliveryAssignment{Project: "demo", Step: StepTest, Node: "/delivery/merger", Kind: "tests"}
	explicit := settings.DeliveryAssignment{Project: "demo", Step: StepTest, AfterMerge: true, Node: "/delivery/caller", Kind: "tests_after_merge"}
	for _, tc := range []struct {
		name        string
		assignments []settings.DeliveryAssignment
		want        StepOwner
	}{
		{"inherits merger", []settings.DeliveryAssignment{merger}, StepOwner{Kind: OwnerMerger}},
		{"explicit after merger", []settings.DeliveryAssignment{merger, explicit}, StepOwner{Kind: OwnerCaller}},
		{"explicit before merger", []settings.DeliveryAssignment{explicit, merger}, StepOwner{Kind: OwnerCaller}},
		{"default", nil, StepOwner{Kind: OwnerCaller}},
		{"other project", []settings.DeliveryAssignment{{Project: "other", Step: StepTest, Node: "/delivery/merger", Kind: "tests"}}, StepOwner{Kind: OwnerCaller}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PipelineFromSettings(settings.Snapshot{DeliveryPipelineCutover: true, DeliveryAssignments: tc.assignments}, "demo")
			if err != nil {
				t.Fatal(err)
			}
			step, ok := p.Find(StepRef{Step: StepTest, AfterMerge: true})
			if !ok || step.Owner != tc.want {
				t.Fatalf("after-merge test owner=%+v found=%t want=%+v", step.Owner, ok, tc.want)
			}
		})
	}
}

func TestReleaseOwnerMergerAndGitHub(t *testing.T) {
	if err := (StepOwner{Kind: OwnerMerger}).validateFor(StepRelease); err != nil {
		t.Fatalf("merger must own release: %v", err)
	}
	if err := (StepOwner{Kind: OwnerGitHub}).validateFor(StepRelease); err == nil {
		t.Fatal("github must not own release")
	}
}
