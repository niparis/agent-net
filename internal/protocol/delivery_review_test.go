package protocol

import "testing"

// Wave 4A-2a: difficulty is the only trigger left for a review. Risk scores
// and sensitive paths no longer require one.
func TestReviewRequiredFromDifficulty(t *testing.T) {
	for _, tc := range []struct {
		name, difficulty string
		required         bool
	}{
		{name: "normal", difficulty: "normal"},
		{name: "unknown"},
		{name: "hard", difficulty: "hard", required: true},
		{name: "very complex", difficulty: "very_complex", required: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := PipelineToday(), testChange()
			c.Difficulty = tc.difficulty
			ev := []Evidence{pass(c, refAccept, 1, nil), pass(c, refTest, 2, map[string]string{FieldSuite: SuiteChanged})}
			ready, missing := p.Ready(refMerge, c, ev)
			if ready == tc.required {
				t.Fatalf("ready=%v missing=%v required=%v", ready, missing, tc.required)
			}
			if tc.required {
				ev = append(ev, pass(c, refReview, 3, map[string]string{FieldIndependent: IndependentFamily}))
				if ok, missing := p.Ready(refMerge, c, ev); !ok {
					t.Fatalf("review pass did not unblock merge: %v", missing)
				}
			}
		})
	}
}
