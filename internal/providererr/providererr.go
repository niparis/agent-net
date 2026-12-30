// Package providererr classifies errors that a model provider returns, and
// reads the reset time out of a usage-limit error. The daemon uses it for
// worker failures and for the limit shown on a live session.
package providererr

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var local = []string{"sqlerror", "sqlite", "database", "tool.error", "tool error"}

// refusedModelMarkers name the model itself as the fault. The rest of
// modelMarkers can also be about a file or an account.
var refusedModelMarkers = []string{"model not found", "model_not_found", "unknown model", "invalid model", "issue with the selected model"}
var modelMarkers = append([]string{"not exist", "no access", "not have access", "model unavailable", "model not available", "not included in your weekly usage"}, refusedModelMarkers...)
var authMarkers = []string{"401", "403", "unauthorized", "forbidden", "not logged in", "authentication", "invalid api key", "invalid_api_key"}
var upstreamMarkers = []string{"402", "payment required", "insufficient", "billing", "funds", "no route", "no-route", "provider.auth", "provider.quota", "provider.rate"}

// limitMarkers are the errors that mean the account is out of quota or rate:
// the session can answer again after a reset.
var limitMarkers = []string{"429", "usage limit", "usage_limit", "session limit", "rate limit", "rate_limit", "quota", "too many requests", "resource_exhausted", "credit balance"}
var capacityMarkers = []string{"at capacity", "overloaded"}
var apiMarkers = []string{"500", "502", "503", "504", "529", "api error", "api_error", "internal server error", "bad gateway", "service unavailable", "overloaded_error", "anthropic api"}

func hasAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// Failure tells whether text is a provider error: model not found or no
// access, auth (401/403), quota, rate limit or capacity, or another API error.
func Failure(text string) bool {
	return failure(text, true)
}

// ModelRefused tells whether text, a provider error, says the provider does not
// know the model or does not give the account access to it. The same model
// fails again on every turn.
func ModelRefused(text string) bool {
	return hasAny(strings.ToLower(text), refusedModelMarkers)
}

// UpstreamFailure is Failure for a harness that names the error kind apart from
// the message, as OpenCode does. It is deliberately conservative: a server
// error alone is not proof of a provider error, so it must not penalize a model.
func UpstreamFailure(text string) bool {
	return failure(text, false)
}

func failure(text string, api bool) bool {
	s := strings.ToLower(text)
	if hasAny(s, local) {
		return false
	}
	if hasAny(s, modelMarkers) || hasAny(s, authMarkers) || hasAny(s, limitMarkers) {
		return true
	}
	if api {
		return hasAny(s, capacityMarkers) || hasAny(s, apiMarkers)
	}
	return hasAny(s, upstreamMarkers)
}

// Limited is a usage limit with the time it ends.
type Limited struct {
	Until  time.Time
	Reason string
	// Known is true when the error named the reset time. Otherwise Until is
	// only a guess, DefaultWait after the error.
	Known bool
}

// DefaultWait is used when the error names no reset time.
const DefaultWait = time.Hour

// maxWait caps a parsed wait so a misread number cannot park a session for good.
const maxWait = 8 * 24 * time.Hour

var (
	hitYour  = regexp.MustCompile(`(?i)hit (?:your|the) ([A-Za-z0-9][A-Za-z0-9 .\-]{0,30}?) (usage limit|rate limit|session limit|limit)`)
	relative = regexp.MustCompile(`(?i)(?:try again|retry|resets?|available again)(?: after)? in\s+(.{1,60})`)
	unitPair = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
	glued    = regexp.MustCompile(`([A-Za-z])(\d)`)
	retryAft = regexp.MustCompile(`(?i)retry[-_ ]after"?\s*[:=]?\s*"?(\d+)`)
	// tryAt is Codex's "try again at 3:39 AM" and "try again at Nov 14th, 2026 4:21 PM".
	tryAt     = regexp.MustCompile(`(?i)try again at\s+(?:([A-Za-z]{3,9})\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(\d{4}),?\s+)?(\d{1,2}):(\d{2})\s*(am|pm)?`)
	clockTime = regexp.MustCompile(`(?i)resets?(?: at| by)?\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?(?:\s*\(([A-Za-z_/+\-0-9]+)\))?`)
	// resetDate is OpenCode's Alibaba token plan: "will reset at 12-11 16:00:00 UTC",
	// with the year before the month when the message gives one.
	resetDate = regexp.MustCompile(`(?i)will reset at\s+(?:(\d{4})-)?(\d{1,2})-(\d{1,2})\s+(\d{1,2}):(\d{2})(?::(\d{2}))?\s*UTC\b`)
)

// maxResetDate caps a reset date the message names. A monthly quota resets
// within a month, so a date further away is a misread.
const maxResetDate = 32 * 24 * time.Hour

// Limit reports whether text is a usage or rate limit, and when it ends,
// counted from at. The reset time comes from "try again in ~N min", a
// retry-after number of seconds, "resets 8am (UTC)" or Codex's "try again at
// 3:39 AM"; otherwise it is one hour after at and Known is false.
func Limit(text string, at time.Time) (Limited, bool) {
	s := strings.ToLower(text)
	if text == "" || hasAny(s, local) || !hasAny(s, limitMarkers) {
		return Limited{}, false
	}
	l := Limited{Until: at.Add(DefaultWait), Reason: reasonOf(text)}
	if d, ok := relativeWait(text); ok {
		l.Until, l.Known = at.Add(d), true
	} else if m := retryAft.FindStringSubmatch(text); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			l.Until, l.Known = at.Add(clampWait(time.Duration(n)*time.Second)), true
		}
	} else if t, ok := tryAgainAt(text, at); ok {
		l.Until, l.Known = t, true
	} else if t, ok := resetOn(text, at); ok {
		l.Until, l.Known = t, true
	} else if t, ok := clockReset(text, at); ok {
		l.Until, l.Known = t, true
	}
	return l, true
}

func clampWait(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultWait
	}
	return min(d, maxWait)
}

func relativeWait(text string) (time.Duration, bool) {
	m := relative.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	var total time.Duration
	// "134h28m52s" has no spaces: split it so each unit ends at a word boundary.
	spaced := glued.ReplaceAllString(m[1], "$1 $2")
	for _, p := range unitPair.FindAllStringSubmatch(spaced, -1) {
		n, err := strconv.ParseFloat(p[1], 64)
		if err != nil {
			continue
		}
		switch strings.ToLower(p[2])[0] {
		case 'h':
			total += time.Duration(n * float64(time.Hour))
		case 'm':
			total += time.Duration(n * float64(time.Minute))
		case 's':
			total += time.Duration(n * float64(time.Second))
		}
	}
	if total <= 0 {
		return 0, false
	}
	return clampWait(total), true
}

// tryAgainAt reads "try again at 3:39 AM", with or without a date before the
// time. The clock is the daemon's local time, as Codex prints it. A time that
// has passed today means tomorrow.
func tryAgainAt(text string, at time.Time) (time.Time, bool) {
	m := tryAt.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	hour, _ := strconv.Atoi(m[4])
	minute, _ := strconv.Atoi(m[5])
	switch strings.ToLower(m[6]) {
	case "am":
		if hour == 12 {
			hour = 0
		}
	case "pm":
		if hour < 12 {
			hour += 12
		}
	}
	if hour > 23 || minute > 59 {
		return time.Time{}, false
	}
	loc := time.Local
	var t time.Time
	if m[1] != "" {
		month, ok := monthByName(m[1])
		day, _ := strconv.Atoi(m[2])
		year, _ := strconv.Atoi(m[3])
		if !ok || day < 1 || day > 31 {
			return time.Time{}, false
		}
		t = time.Date(year, month, day, hour, minute, 0, 0, loc)
	} else {
		local := at.In(loc)
		t = time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
		if !t.After(at) {
			t = t.AddDate(0, 0, 1)
		}
	}
	if !t.After(at) || t.Sub(at) > maxWait {
		return time.Time{}, false
	}
	return t, true
}

func monthByName(name string) (time.Month, bool) {
	name = strings.ToLower(name)
	if len(name) < 3 {
		return 0, false
	}
	for m := time.January; m <= time.December; m++ {
		if strings.HasPrefix(strings.ToLower(m.String()), name[:3]) {
			return m, true
		}
	}
	return 0, false
}

// resetOn reads a UTC reset date: "will reset at 12-11 16:00:00 UTC". Without a
// year it is the next such date after at. A date in the past, or more than
// maxResetDate away, is not believed.
func resetOn(text string, at time.Time) (time.Time, bool) {
	m := resetDate.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	month, _ := strconv.Atoi(m[2])
	day, _ := strconv.Atoi(m[3])
	hour, _ := strconv.Atoi(m[4])
	minute, _ := strconv.Atoi(m[5])
	second := 0
	if m[6] != "" {
		second, _ = strconv.Atoi(m[6])
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	var t time.Time
	if m[1] != "" {
		year, _ := strconv.Atoi(m[1])
		t = time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	} else {
		t = time.Date(at.UTC().Year(), time.Month(month), day, hour, minute, second, 0, time.UTC)
		if !t.After(at) {
			t = t.AddDate(1, 0, 0)
		}
	}
	if !t.After(at) || t.Sub(at) > maxResetDate {
		return time.Time{}, false
	}
	return t, true
}

// clockReset reads "resets 8am (UTC)" or "resets at 15:30". Without a zone
// the clock is the daemon's local time, as Claude Code prints it.
func clockReset(text string, at time.Time) (time.Time, bool) {
	m := clockTime.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	hour, _ := strconv.Atoi(m[1])
	minute := 0
	if m[2] != "" {
		minute, _ = strconv.Atoi(m[2])
	}
	switch strings.ToLower(m[3]) {
	case "am":
		if hour == 12 {
			hour = 0
		}
	case "pm":
		if hour < 12 {
			hour += 12
		}
	case "":
		if m[2] == "" { // "resets 8" is not a time
			return time.Time{}, false
		}
	}
	if hour > 23 || minute > 59 {
		return time.Time{}, false
	}
	loc := time.Local
	if m[4] != "" {
		if l, err := time.LoadLocation(m[4]); err == nil {
			loc = l
		}
	}
	local := at.In(loc)
	t := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
	if !t.After(at) {
		t = t.AddDate(0, 0, 1)
	}
	if t.Sub(at) > maxWait {
		return time.Time{}, false
	}
	return t, true
}

func reasonOf(text string) string {
	if m := hitYour.FindStringSubmatch(text); m != nil {
		return strings.TrimSpace(m[1]) + " " + strings.ToLower(m[2])
	}
	s := strings.ToLower(text)
	switch {
	case strings.Contains(s, "usage limit") || strings.Contains(s, "usage_limit"):
		return "usage limit"
	case strings.Contains(s, "session limit"):
		return "session limit"
	case strings.Contains(s, "quota") || strings.Contains(s, "credit balance") || strings.Contains(s, "resource_exhausted"):
		return "quota"
	}
	return "rate limit"
}
