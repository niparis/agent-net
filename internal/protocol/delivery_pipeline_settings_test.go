package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

func TestPipelineSettingsCustomRequirements(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, Values: []settings.Value{
		{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review:findings_open=0","test:suite"]`)},
	}}
	p, err := PipelineFromSettings(snap, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if tests, _, _ := p.Shorthand(); tests != ShorthandCustom {
		t.Fatalf("custom pipeline shorthand = %q", tests)
	}
	merge, _ := p.Find(StepRef{Step: StepMerge})
	var review, test bool
	for _, req := range merge.Requires {
		if req.Step == StepReview && req.Fields[FieldFindingsOpen] == "0" {
			review = true
		}
		if req.Step == StepTest && req.Fields[FieldSuite] == FieldAny {
			test = true
		}
	}
	if !review || !test {
		t.Fatalf("custom merge requirements: %+v", merge.Requires)
	}
}

func TestPipelineSettingsPreserveDeliveryBaseline(t *testing.T) {
	choices := map[string][]string{
		SettingTestsBeforeMerge: {TestsOptional, TestsSuite, TestsSuiteNewTests, TestsSuiteNewTestsReview},
		SettingMergeAuthority:   {MergeFull, MergeDelegated, MergeAsk},
		SettingDeployRule:       {DeployBrief, DeployAsk, DeployOwner},
	}
	aliases := map[string]string{SettingTestsBeforeMerge: "delivery.tests_before_merge", SettingMergeAuthority: "delivery.merge_authority", SettingDeployRule: "delivery.deploy_rule"}
	for name, values := range choices {
		for _, value := range values {
			alias := aliases[name]
			raw, _ := json.Marshal(value)
			canonical, err := settings.DeliveryCanonicalValue(alias, raw)
			if err != nil {
				t.Fatal(err)
			}
			snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, Values: []settings.Value{{Key: settings.DeliveryCanonicalKey(alias), Level: "repo", Scope: "demo", Value: canonical}}}
			legacy := NodeRulesFor(map[string]string{name: value})
			current := NodeRulesWithSettings(nil, snap, "demo")
			if current != legacy || MergeRuleText(current.MergeAuthority, snap, "demo") != MergeRuleText(legacy.MergeAuthority, settings.Snapshot{}, "") || DeployRuleText(current.DeployRule, snap, "demo") != DeployRuleText(legacy.DeployRule, settings.Snapshot{}, "") {
				t.Fatalf("%s=%s: current %+v, legacy %+v", name, value, current, legacy)
			}
			p, err := PipelineFromSettings(snap, "demo")
			if err != nil {
				t.Fatal(err)
			}
			tests, merge, deploy := p.Shorthand()
			if tests != current.TestsBeforeMerge || merge != current.MergeAuthority || deploy != current.DeployRule {
				t.Fatalf("%s=%s: pipeline %s %s %s, rules %+v", name, value, tests, merge, deploy, current)
			}
		}
	}
}

func TestPipelineSettingsRenderGraphApprovalOwner(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true,
		DeliveryAssignments: []settings.DeliveryAssignment{{Project: "demo", Step: StepApprove, Node: "reviewer", Kind: "approves"}}}
	p, err := PipelineFromSettings(snap, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, merge, _ := p.Shorthand(); merge != ShorthandCustom {
		t.Fatalf("graph approver shorthand = %q", merge)
	}
	if got := snap.String("delivery.merge_authority", settings.Where{Repo: "demo"}); got != ShorthandCustom {
		t.Fatalf("settings shorthand = %q", got)
	}
	text := MergeRuleText(ShorthandCustom, snap, "demo")
	if !strings.Contains(text, "reviewer") || !strings.Contains(text, "approval") {
		t.Fatalf("approval rule text = %q", text)
	}
	if note := AuthorityNote(true, false, ShorthandCustom); !strings.Contains(note, MergeAskText) {
		t.Fatalf("custom authority fallback = %q", note)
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

func TestPipelineSettingsRenderCustomDeployApprover(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true,
		DeliveryAssignments: []settings.DeliveryAssignment{{Project: "demo", Step: StepApprove, For: StepDeploy, AfterMerge: true, Node: "release-lead", Kind: "approves_deploy"}}}
	if got := snap.String("delivery.deploy_rule", settings.Where{Repo: "demo"}); got != ShorthandCustom {
		t.Fatalf("deploy shorthand = %q", got)
	}
	text := DeployRuleText(ShorthandCustom, snap, "demo")
	if !strings.Contains(text, "release-lead") || !strings.Contains(text, "deploy") {
		t.Fatalf("custom deploy rule text = %q", text)
	}
}

func TestMergeSuiteAndTestsAddedBothRequired(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true, Values: []settings.Value{{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review","test:suite","test:tests_added"]`)}}}
	for _, canonical := range []bool{true, false} {
		var p Pipeline
		var err error
		if canonical {
			p, err = PipelineFromSettings(snap, "demo")
		} else {
			p, err = PipelineFromShorthand(TestsSuiteNewTests, MergeFull, DeployBrief)
		}
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, step := range p.Steps {
			if step.Step == StepMerge {
				for _, req := range step.Requires {
					if req.Step == StepTest {
						found = req.Fields[FieldSuite] == FieldAny && req.Fields[FieldTestsAdded] == FieldYes
					}
				}
			}
		}
		if !found {
			t.Errorf("canonical=%v: suite and tests_added must both be required: %+v", canonical, p)
		}
	}
}

// A repo whose stored merge requirements still name the old bare "review"
// copied from the default reads as the suite shorthand: review is not required.
func TestPipelineSettingsIgnoreLegacyBareReview(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, Values: []settings.Value{
		{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review","test:suite"]`)},
	}}
	p, err := PipelineFromSettings(snap, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if tests, _, _ := p.Shorthand(); tests != TestsSuite {
		t.Fatalf("legacy bare review reads as %q, want %q", tests, TestsSuite)
	}
	if step, ok := p.Find(refReview); !ok || step.Owner.Kind != OwnerNone {
		t.Fatalf("legacy bare review step = %+v, found %v", step, ok)
	}
	c := testChange()
	ev := []Evidence{pass(c, refAccept, 1, nil), pass(c, refTest, 2, map[string]string{FieldSuite: SuiteChanged})}
	if ok, missing := p.Ready(refMerge, c, ev); !ok {
		t.Fatalf("merge waited for review: %v", missing)
	}
}

// A clean review requirement still turns review on, even in a combination the
// shorthand cannot express.
func TestPipelineSettingsTurnReviewOnForACleanReview(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, Values: []settings.Value{
		{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review:findings_open=0","test:suite"]`)},
	}}
	p, err := PipelineFromSettings(snap, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if step, _ := p.Find(refReview); step.Owner.Kind != OwnerCaller {
		t.Fatalf("review owner = %s, want caller", step.Owner.Kind)
	}
	c := testChange()
	ev := []Evidence{pass(c, refAccept, 1, nil), pass(c, refTest, 2, map[string]string{FieldSuite: SuiteChanged})}
	if ok, _ := p.Ready(refMerge, c, ev); ok {
		t.Fatal("merge passed without the required review")
	}
	ev = append(ev, pass(c, refReview, 3, map[string]string{FieldFindingsOpen: "0"}))
	if ok, missing := p.Ready(refMerge, c, ev); !ok {
		t.Fatalf("a clean review did not unblock merge: %v", missing)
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
