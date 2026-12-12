package protocol

import (
	"strings"
	"unicode"
)

// Defects found after a worker's hand-back (difficulty calibration, part 4).
// The owner files one from the TUI. A defect counts against the worker's
// quality and feeds the picker.

const (
	// RateNoteMax is the bytes kept from the one-line note.
	RateNoteMax = 200
	// RateKindDefectLater is a defect found after the hand-back (or after
	// merge). Each report adds RateSeverityMin to RateSeverityMax points of
	// rework to the task.
	RateKindDefectLater = "defect_found_later"
	// RateKindBriefDefect is rework caused by a bad brief: the caller's own
	// brief, or a lead's brief for a member. It is charged to the briefing
	// session and never to the worker, so it does not change the worker's
	// quality data.
	RateKindBriefDefect = "brief_defect"
	// RateSeverityMin and RateSeverityMax are the severity scale of a late
	// defect report.
	RateSeverityMin = 1
	RateSeverityMax = 4
)

// RateRequest is one defect found later on a worker's task, or one brief
// defect.
type RateRequest struct {
	// Worker is the session ID of the finished worker, as the end notice names
	// it.
	Worker string `json:"worker"`
	// Kind is RateKindDefectLater or RateKindBriefDefect.
	Kind string `json:"kind,omitempty"`
	// Severity is 1 to 4 on a defect report, and required there. It adds that
	// many points of rework to the worker's task.
	Severity int `json:"severity,omitempty"`
	// Note is one optional line that describes the defect.
	Note string `json:"note,omitempty"`
}

// DefectRequest is the owner's OpWorkerDefect: one defect found later on a
// worker's task.
type DefectRequest struct {
	Worker   string `json:"worker"`
	Severity int    `json:"severity"`
	Note     string `json:"note,omitempty"`
}

// RateFrame is "rate.add", daemon to gateway: the defect and the session that
// gives it. The gateway checks the session belongs to the sending node.
type RateFrame struct {
	RateRequest
	Rater string `json:"rater_session"`
}

// RateResult answers a defect report. Accepted is false when the worker was not
// started by the caller or is unknown; Reason says why.
type RateResult struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
	Worker   string `json:"worker,omitempty"`
	Kind     string `json:"kind,omitempty"`
	// Defect is the worker_defects row a defect_found_later call filed.
	Defect int64 `json:"defect,omitempty"`
	// BriefDefect is the worker_defects row a brief_defect call wrote.
	BriefDefect int64  `json:"brief_defect,omitempty"`
	Severity    int    `json:"severity,omitempty"`
	Model       string `json:"model,omitempty"`
	Harness     string `json:"harness,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Difficulty  string `json:"difficulty,omitempty"`
	At          int64  `json:"at,omitempty"`
}

// ValidRateSeverity tells whether a late defect severity is on the 1 to 4
// scale.
func ValidRateSeverity(severity int) bool {
	return severity >= RateSeverityMin && severity <= RateSeverityMax
}

// CleanRateNote makes a defect note one short, printable line: control
// characters become spaces, whitespace collapses, and the text is cut to
// RateNoteMax bytes. An empty note stays empty.
func CleanRateNote(note string) string {
	note = strings.ToValidUTF8(note, "")
	note = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, note)
	note = strings.Join(strings.Fields(note), " ")
	if len(note) > RateNoteMax {
		note = note[:RateNoteMax]
		note = strings.ToValidUTF8(note, "")
		note = strings.TrimSpace(note)
	}
	return note
}
