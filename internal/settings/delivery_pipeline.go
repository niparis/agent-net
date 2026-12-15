package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// DeliveryAssignment is the graph edge that assigns a step to a node.
type DeliveryAssignment struct {
	Project    string `json:"project"`
	Step       string `json:"step"`
	For        string `json:"for,omitempty"`
	AfterMerge bool   `json:"after_merge,omitempty"`
	Node       string `json:"node"`
	Kind       string `json:"kind"`
}

// DeliveryCanonicalKey names the ordered pipeline component represented by a
// legacy delivery shorthand. Empty means the setting is not a shorthand.
func DeliveryCanonicalKey(key string) string {
	if key == "delivery.tests_before_merge" {
		return "delivery.pipeline.merge.requires"
	}
	return ""
}

// DeliveryShorthandKey is the legacy view of a canonical component.
func DeliveryShorthandKey(key string) string {
	if DeliveryCanonicalKey("delivery.tests_before_merge") == key {
		return "delivery.tests_before_merge"
	}
	return ""
}

// DeliveryCanonicalValue converts a shorthand value to its pipeline rule.
func DeliveryCanonicalValue(key string, raw json.RawMessage) (json.RawMessage, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("delivery shorthand must be a string")
	}
	var result any
	switch key {
	case "delivery.tests_before_merge":
		// Review is opt-in: only the review choice names it, as a clean
		// review, so no default asks every change for one.
		requires := []string{"accept"}
		switch value {
		case "optional":
		case "suite":
			requires = append(requires, "test:suite")
		case "suite-new-tests":
			requires = append(requires, "test:suite", "test:tests_added")
		case "suite-new-tests-review":
			requires = append(requires, "test:suite", "test:tests_added", "review:findings_open=0")
		default:
			return nil, fmt.Errorf("invalid tests shorthand %q", value)
		}
		sort.Strings(requires)
		result = requires
	default:
		return nil, fmt.Errorf("unknown delivery shorthand %q", key)
	}
	return json.Marshal(result)
}

// DeliveryShorthandValue reads a shorthand from one canonical pipeline rule.
// A combination the shorthand cannot express is reported as custom.
func DeliveryShorthandValue(key string, raw json.RawMessage) (json.RawMessage, error) {
	if key != "delivery.tests_before_merge" {
		return nil, fmt.Errorf("unknown delivery shorthand %q", key)
	}
	choices := []string{"optional", "suite", "suite-new-tests", "suite-new-tests-review"}
	d, _ := DefinitionFor(DeliveryCanonicalKey(key))
	canonical, err := d.Codec(raw)
	if err != nil {
		return nil, err
	}
	canonical = withoutBareReview(canonical)
	for _, choice := range choices {
		b, _ := json.Marshal(choice)
		want, _ := DeliveryCanonicalValue(key, b)
		if bytes.Equal(canonical, want) {
			return b, nil
		}
	}
	return json.Marshal("custom")
}

// withoutBareReview drops the legacy bare "review" item from a stored rule.
// Before review became opt-in every merge required review, so old rows name it
// alone; it means nothing now, while review:findings_open=0 still asks for one.
func withoutBareReview(raw json.RawMessage) json.RawMessage {
	var items []string
	if json.Unmarshal(raw, &items) != nil {
		return raw
	}
	kept := make([]string, 0, len(items))
	for _, item := range items {
		if item != "review" {
			kept = append(kept, item)
		}
	}
	b, err := json.Marshal(kept)
	if err != nil {
		return raw
	}
	return b
}
