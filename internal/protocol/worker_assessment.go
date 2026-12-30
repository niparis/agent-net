package protocol

import (
	"fmt"
	"sort"
	"unicode/utf8"
)

// Caps for text fields returned by detail=full of agent_workers_find.
const (
	WorkerReadTaskMax       = 512
	WorkerReadTitleMax      = 256
	WorkerReadPickerNoteMax = 2048
	WorkerReadReasonMax     = 512
	WorkerReadReasonLimit   = 16
	WorkerReadErrorMax      = 512
)

// WorkerSortKey is the descending order key used by agent_workers_find and
// gateway-side worker paging.
func WorkerSortKey(startedAt int64, sessionID string) string {
	return fmt.Sprintf("%020d|%s", startedAt, sessionID)
}

// CapWorkerText keeps a UTF-8-safe prefix of s up to max bytes and appends a
// truncation marker with the original byte length when s is longer.
func CapWorkerText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	end := max
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return fmt.Sprintf("%s... (truncated, %d bytes)", s[:end], len(s)), true
}

// CapWorkerAssessment returns a copy of a with PickRows and PickQuota dropped
// and long text fields capped. When nothing needs changing, it returns a and
// false.
func CapWorkerAssessment(a *WorkerAssessment) (*WorkerAssessment, bool) {
	if a == nil {
		return nil, false
	}
	changed := len(a.PickRows) > 0 || a.PickQuota != nil
	note, cut := CapWorkerText(a.PickerNote, WorkerReadPickerNoteMax)
	changed = changed || cut
	errText, cut := CapWorkerText(a.Error, WorkerReadErrorMax)
	changed = changed || cut
	var reasons map[string]string
	if len(a.Reasons) > WorkerReadReasonLimit {
		changed = true
	} else {
		for _, v := range a.Reasons {
			if len(v) > WorkerReadReasonMax {
				changed = true
				break
			}
		}
	}
	if !changed {
		return a, false
	}
	cp := *a
	cp.PickerNote = note
	cp.Error = errText
	cp.PickRows = nil
	cp.PickQuota = nil
	if len(a.Reasons) > 0 {
		keys := make([]string, 0, len(a.Reasons))
		for k := range a.Reasons {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > WorkerReadReasonLimit {
			keys = keys[:WorkerReadReasonLimit]
		}
		reasons = make(map[string]string, len(keys))
		for _, k := range keys {
			v, _ := CapWorkerText(a.Reasons[k], WorkerReadReasonMax)
			reasons[k] = v
		}
		cp.Reasons = reasons
	}
	return &cp, true
}

// WorkerAssessment is one judge result for a worker run. RunID identifies the
// start so a retried gateway write cannot create a second row.
type WorkerAssessment struct {
	RunID        string  `json:"run_id"`
	SessionID    string  `json:"session_id"`
	StartedAt    int64   `json:"started_at"`
	AssessedAt   int64   `json:"assessed_at"`
	Reasoning    int     `json:"reasoning"`
	Scope        int     `json:"scope"`
	Coupling     int     `json:"coupling"`
	Uncertainty  int     `json:"uncertainty"`
	Verification int     `json:"verification"`
	Risk         int     `json:"risk"`
	D            float64 `json:"d"`
	Label        string  `json:"label"`
	Bottleneck   string  `json:"bottleneck,omitempty"`
	Confidence   string  `json:"confidence,omitempty"`
	RulesVersion string  `json:"rules_version"`
	JudgeHarness string  `json:"judge_harness"`
	JudgeModel   string  `json:"judge_model"`
	// ElapsedMS is how long the judge took, in milliseconds. The start log
	// reads it to say where a worker start spent its time.
	ElapsedMS   int64             `json:"elapsed_ms,omitempty"`
	Reasons     map[string]string `json:"reasons,omitempty"`
	PickerLabel string            `json:"picker_label"`
	// PickerNote is the picker's full explanation for the chosen model, stored
	// with the start so the owner's worker view can show why it was chosen.
	// Empty for runs recorded before this field existed.
	PickerNote string `json:"picker_note,omitempty"`
	// PickRows is the automatic pick's row for each candidate, with the note
	// above written from them. It travels with the start like the note, so a
	// queued start keeps it until it runs. Empty when the start was not picked.
	PickRows []PickCandidate `json:"pick_rows,omitempty"`
	// PickQuota is what the same pick read of the quota windows (decision
	// 0191). It travels and is stored with the rows.
	PickQuota *PickQuota `json:"pick_quota,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// DifficultyLine is the one-line score profile: the six scores, D and label.
func (a WorkerAssessment) DifficultyLine() string {
	return fmt.Sprintf("R%d S%d C%d U%d V%d K%d · D %.2f · %s", a.Reasoning, a.Scope, a.Coupling, a.Uncertainty, a.Verification, a.Risk, a.D, a.Label)
}

func (a WorkerAssessment) Summary(picker string) string {
	if a.Error != "" {
		return "no assessment (" + a.Error + ")"
	}
	return a.DifficultyLine() + " (" + picker + ": " + a.PickerLabel + ")"
}

// WorkerOwnerLine is the line the caller passes on to its user when it starts
// a worker: the model and the difficulty the judge gave. Empty when the start
// was not assessed (a continued worker keeps its earlier level).
func WorkerOwnerLine(a *WorkerAssessment, model string) string {
	if a == nil {
		return ""
	}
	if model == "" {
		model = "the chosen model"
	}
	level := WorkerLevel(a)
	switch {
	case a.Error != "":
		return fmt.Sprintf("Tell your user: worker on %s, difficulty %s (no assessment: %s).", model, level, a.Error)
	case level != a.Label:
		return fmt.Sprintf("Tell your user: worker on %s, difficulty %s (the judge said %s, D %.2f, with low confidence).", model, level, a.Label, a.D)
	}
	return fmt.Sprintf("Tell your user: worker on %s, difficulty %s (D %.2f; R%d S%d C%d U%d V%d K%d).", model, level, a.D, a.Reasoning, a.Scope, a.Coupling, a.Uncertainty, a.Verification, a.Risk)
}

// WorkerLevel is the level the worker chooser uses: the judge's label, or
// normal when the judge is missing, failed, timed out or has low confidence.
func WorkerLevel(a *WorkerAssessment) string {
	if a == nil || a.Error != "" || a.Label == "" || a.Confidence == "low" {
		return "normal"
	}
	if _, err := DifficultyFit(0, a.Label, nil); err != nil {
		return "normal"
	}
	return a.Label
}
