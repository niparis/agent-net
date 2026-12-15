package protocol

import "testing"

// Wave 4A-2b: difficulty no longer skips or triggers review. When merge
// requires review, it is required regardless of difficulty, with no
// independence requirement.
func TestReviewNotGatedByDifficulty(t *testing.T) {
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
			if ready, _ := p.Ready(refMerge, c, ev); ready {
				t.Fatalf("merge ready without review for difficulty %q", tc.difficulty)
			}
			ev = append(ev, pass(c, refReview, 3, nil))
			if ok, missing := p.Ready(refMerge, c, ev); !ok {
				t.Fatalf("review pass did not unblock merge: %v", missing)
			}
		})
	}
}
