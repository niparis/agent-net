package protocol

import (
	"strings"
	"unicode/utf8"
)

// A caller cannot override the worker picker without the owner. Selection
// fields are harness, model, provider, effort, not_family and machine on a
// worker start. A start that sets one goes ahead only when the owner's own
// words are found in what he typed in any session (owner_words, see
// owner_words.go) or in a message he sent in person. Without
// them the start is refused with OverrideNeedsOwner (decision 0196): there is
// no Desk ask and no held start. The owner's own command line and TUI need no
// such proof.

// OverrideNeedsOwner is the one line that refuses a start with selection
// fields and no matching owner words.
const OverrideNeedsOwner = "model choice needs the owner: ask your lead, or the CTO if it is your lead, then start again with owner_words quoting what he typed"

// How a start with selection fields went ahead, in WorkerStartResult.SelectionPath.
const (
	SelectionOwnerWords = "owner_words"
)

// MinOwnerWordsRunes and MaxOwnerWordsRunes bound the quote of owner_words. A
// quote must contain text, and a long one is not a quote.
const (
	MinOwnerWordsRunes = 1
	MaxOwnerWordsRunes = 300
)

// SelectionFields names the selection fields the request sets, as name=value
// in a fixed order. A model of "auto" is the picker's own choice and counts as
// not set. A start that sets none is not an override.
func (p WorkerStartRequest) SelectionFields() []string {
	var out []string
	add := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, name+"="+value)
		}
	}
	add("harness", p.Harness)
	if m := strings.TrimSpace(p.Model); m != "auto" {
		add("model", m)
	}
	add("provider", p.Provider)
	add("effort", p.Effort)
	var families []string
	for _, f := range p.NotFamily {
		if f = strings.TrimSpace(f); f != "" {
			families = append(families, f)
		}
	}
	add("not_family", strings.Join(families, ","))
	add("machine", p.Machine)
	return out
}

// WithoutSelection is the request with the selection fields, the owner's words
// and the reason cleared: what the picker decides is then the picker's.
func (p WorkerStartRequest) WithoutSelection() WorkerStartRequest {
	p.Harness, p.Model, p.Provider, p.Effort, p.Machine = "", "", "", "", ""
	p.NotFamily = nil
	p.OwnerWords, p.Reason = "", ""
	return p
}

// NormalizeOwnerWords lower-cases text and folds every run of white space to
// one space, so a quote matches whatever the line breaks and capitals were.
func NormalizeOwnerWords(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// OwnerWordsQuoteFits tells whether a quote is long enough, and not too long,
// to be checked at all: 1 to 300 characters after white space is normalised.
func OwnerWordsQuoteFits(quote string) bool {
	n := utf8.RuneCountInString(NormalizeOwnerWords(quote))
	return n >= MinOwnerWordsRunes && n <= MaxOwnerWordsRunes
}

// OwnerWordsMatch tells whether the quote appears in one of the owner's
// prompts, after both are normalised. Short answers must match a whole
// message so a word inside a refusal cannot count as approval.
func OwnerWordsMatch(quote string, prompts []string) bool {
	if !OwnerWordsQuoteFits(quote) {
		return false
	}
	quote = NormalizeOwnerWords(quote)
	short := utf8.RuneCountInString(quote) < 8
	if short {
		quote = normalizeOwnerAnswer(quote)
		if quote == "" {
			return false
		}
	}
	for _, p := range prompts {
		if short {
			if normalizeOwnerAnswer(p) == quote {
				return true
			}
			continue
		}
		if strings.Contains(NormalizeOwnerWords(p), quote) {
			return true
		}
	}
	return false
}

func normalizeOwnerAnswer(s string) string {
	return strings.TrimSpace(strings.TrimRight(NormalizeOwnerWords(s), ".!?"))
}

// OwnerRecordMatch is the one check of a quote against one kept record of the
// owner's words. An exact record is the label of an option he picked: the agent
// wrote it, so only the whole label counts, or "do not delete it" would hold
// "delete it". Any other record is his own text; only quotes of eight or more characters
// can match a part of it.
func OwnerRecordMatch(quote, text string, exact bool) bool {
	if !exact {
		return OwnerWordsMatch(quote, []string{text})
	}
	return OwnerWordsQuoteFits(quote) && NormalizeOwnerWords(quote) == NormalizeOwnerWords(text)
}

// DifficultyLevels is the tier order, weakest first.
var DifficultyLevels = []string{"trivial", "simple", "normal", "hard", "very_complex"}

// levelIndex is the place of a level in DifficultyLevels, or -1.
func levelIndex(level string) int {
	for i, l := range DifficultyLevels {
		if l == level {
			return i
		}
	}
	return -1
}
