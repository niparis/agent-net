package protocol

import "testing"

// Wave 4A-2b: review is opt-in, and difficulty no longer triggers it. No
// label, including hard and very complex, makes merge wait for a review.
func TestReviewIsNotGatedByDifficulty(t *testing.T) {
	for _, tc := range []struct {
		name, difficulty string
	}{
		{name: "normal", difficulty: "normal"},
		{name: "unknown"},
		{name: "hard", difficulty: "hard"},
		{name: "very complex", difficulty: "very_complex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := PipelineToday(), testChange()
			c.Difficulty = tc.difficulty
			ev := []Evidence{pass(c, refAccept, 1, nil), pass(c, refTest, 2, map[string]string{FieldSuite: SuiteChanged})}
			if ok, missing := p.Ready(refMerge, c, ev); !ok {
				t.Fatalf("merge waited for review at difficulty %q: %v", tc.difficulty, missing)
			}
			for _, st := range p.Status(c, ev) {
				if st.Step == StepReview && st.State != StepStateSkipped {
					t.Fatalf("review state at difficulty %q = %s", tc.difficulty, st.State)
				}
			}
		})
	}
}
