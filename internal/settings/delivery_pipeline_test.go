package settings_test

import (
	"encoding/json"
	"testing"

	. "github.com/niparis/agent-net/internal/settings"
)

// Wave 4B-1a removed the merge authority and deploy rule shorthands. Older
// values in a stored snapshot must not bring them back.
func TestDeliveryPipelineShorthandReadsCanonicalRules(t *testing.T) {
	s := Snapshot{DeliveryPipelineCutover: true, Values: []Value{
		{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["review:findings_open=0"]`)},
	}}
	for _, tc := range []struct{ key, want string }{
		{"delivery.tests_before_merge", `"custom"`},
	} {
		got, err := s.Resolve(tc.key, Where{Repo: "demo"})
		if err != nil || string(got.Value) != tc.want {
			t.Fatalf("%s = %s, %v; want %s", tc.key, got.Value, err, tc.want)
		}
	}
	for _, gone := range []string{"delivery.merge_authority", "delivery.deploy_rule", "delivery.merge_text_full", "delivery.deploy_text_brief"} {
		if _, err := s.Resolve(gone, Where{Repo: "demo"}); err == nil {
			t.Errorf("%s is still a setting", gone)
		}
	}
}

func TestDeliveryPipelineRejectsUnknownRequirement(t *testing.T) {
	d, ok := DefinitionFor("delivery.pipeline.merge.requires")
	if !ok {
		t.Fatal("merge requirements are missing")
	}
	if _, err := d.Codec(json.RawMessage(`["test:unknown"]`)); err == nil {
		t.Fatal("unknown requirement was accepted")
	}
}

// Wave 4A-2a removed the risk threshold. Older values in a stored snapshot
// must not bring the setting back.
func TestDeliveryReviewRiskSettingIsGone(t *testing.T) {
	if _, ok := DefinitionFor("delivery.pipeline.review.required_risk"); ok {
		t.Fatal("delivery.pipeline.review.required_risk is still a setting")
	}
}

// Review is opt-in: only the suite-new-tests-review choice names it, and then
// as a clean review. Every other choice leaves it out, so no default forces
// one on a change.
func TestDeliveryRequirementsLeaveReviewOffByDefault(t *testing.T) {
	for _, tc := range []struct{ choice, want string }{
		{"optional", `["accept"]`},
		{"suite", `["accept","test:suite"]`},
		{"suite-new-tests", `["accept","test:suite","test:tests_added"]`},
		{"suite-new-tests-review", `["accept","review:findings_open=0","test:suite","test:tests_added"]`},
	} {
		raw, _ := json.Marshal(tc.choice)
		got, err := DeliveryCanonicalValue("delivery.tests_before_merge", raw)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s = %s, %v; want %s", tc.choice, got, err, tc.want)
		}
	}
}

// A stored row copied from the old default still names the bare "review" item.
// It no longer asks for a review: the row reads as the shorthand it was.
func TestLegacyBareReviewRequirementIsIgnored(t *testing.T) {
	for _, tc := range []struct{ stored, want string }{
		{`["accept","review","test:suite"]`, `"suite"`},
		{`["accept","review"]`, `"optional"`},
		{`["accept","review","test:suite","test:tests_added"]`, `"suite-new-tests"`},
		{`["accept","review:findings_open=0","test:suite","test:tests_added"]`, `"suite-new-tests-review"`},
	} {
		got, err := DeliveryShorthandValue("delivery.tests_before_merge", json.RawMessage(tc.stored))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s reads %s, %v; want %s", tc.stored, got, err, tc.want)
		}
	}
}
