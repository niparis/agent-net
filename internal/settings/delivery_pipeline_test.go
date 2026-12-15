package settings_test

import (
	"testing"

	. "github.com/niparis/agent-net/internal/settings"
)

// Wave 4B-1b removed the last pipeline settings. Older values in a stored
// snapshot must not bring them back, and a write is refused as an unknown key.
func TestDeliveryPipelineSettingsAreGone(t *testing.T) {
	s := Snapshot{DeliveryPipelineCutover: true, Values: []Value{}}
	for _, gone := range []string{
		"delivery.pipeline.merge.requires",
		"delivery.tests_before_merge",
		"delivery.merge_authority",
		"delivery.deploy_rule",
	} {
		if _, err := s.Resolve(gone, Where{Repo: "demo"}); err == nil {
			t.Errorf("%s is still a setting", gone)
		}
		if _, ok := DefinitionFor(gone); ok {
			t.Errorf("%s is still in the recipe", gone)
		}
		if _, ok := FixedDefault(gone); ok {
			t.Errorf("%s is still a fixed value", gone)
		}
	}
}

// Wave 4A-2a removed the risk threshold. Older values in a stored snapshot
// must not bring the setting back.
func TestDeliveryReviewRiskSettingIsGone(t *testing.T) {
	if _, ok := DefinitionFor("delivery.pipeline.review.required_risk"); ok {
		t.Fatal("delivery.pipeline.review.required_risk is still a setting")
	}
}
