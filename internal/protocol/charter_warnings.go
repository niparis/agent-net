package protocol

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"
)

// charterSizeHints name the size a field wants, for the advisory warning an
// owner sees on a value that holds connection detail.
var charterSizeHints = map[string]string{
	"purpose":          "one sentence, up to 160 characters",
	"maturity":         "one line",
	"accepts":          "at most 6 short items",
	"refuses":          "at most 6 short items",
	"feature_requests": "names and pointers",
	"escalate":         "at most 6 short items",
	"maturity_note":    "one line",
	"rules":            "short free text",
}

var (
	ipv4Pattern        = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	ipv6Pattern        = regexp.MustCompile(`(?i)(?:[0-9a-f]{0,4}:){2,7}[0-9a-f]{0,4}(?:%[a-z0-9_.-]+)?`)
	tokenPattern       = regexp.MustCompile(`(?i)\b(?:bearer\s+|(?:token|api[_-]?key|access[_-]?token|secret|password)\s*[:=]\s*)[a-z0-9._~+/=-]{8,}`)
	knownTokenPattern  = regexp.MustCompile(`(?i)\b(?:sk|gh[pousr]|github_pat|glpat|xox[baprs]|npm|pypi|akia)[_-][a-z0-9_-]{12,}\b`)
	jwtPattern         = regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\b`)
	windowsPathPattern = regexp.MustCompile(`(?i)(?:^|[\s="'(])(?:[a-z]:\\|\\\\)[^\s,;]+`)
)

// CharterValueWarning advises about a value that is too detailed for a
// per-turn charter. It never rejects or changes the value.
func CharterValueWarning(attr, value string) string {
	if !ValidCharterAttribute(attr) || value == "" {
		return ""
	}
	if !containsIPAddress(value) && !containsTokenLikeString(value) && !containsAbsolutePath(value) {
		return ""
	}
	return fmt.Sprintf("too long/too detailed for a charter: keep it to %s; put detail in AGENTS.md", charterSizeHints[attr])
}

// CharterWarnings returns advisory warnings for the saved charter.
func CharterWarnings(c Charter) []string {
	fields := []struct{ name, value string }{
		{"purpose", c.Purpose}, {"maturity", c.Maturity}, {"accepts", c.Accepts}, {"refuses", c.Refuses}, {"feature_requests", c.FeatureRequests}, {"escalate", c.Escalate}, {"maturity_note", c.MaturityNote}, {"rules", c.Rules},
	}
	var warnings []string
	total := 0
	for _, field := range fields {
		total += utf8.RuneCountInString(field.value)
		if warning := CharterValueWarning(field.name, field.value); warning != "" {
			warnings = append(warnings, field.name+": "+warning)
		}
	}
	if total > 1200 {
		warnings = append(warnings, "the whole charter exceeds 1200 characters: the project's agent reads it every turn")
	}
	if utf8.RuneCountInString(c.Purpose) > 160 {
		warnings = append(warnings, "purpose exceeds 160 characters: the owner reads it on the Graph card")
	}
	for _, field := range []struct{ name, value string }{{"accepts", c.Accepts}, {"refuses", c.Refuses}, {"escalate", c.Escalate}} {
		nonempty := SplitCharterList(field.value)
		if len(nonempty) > 6 {
			warnings = append(warnings, field.name+" has more than 6 items: use short categories so the agent can scan them")
		}
		if (field.name == "accepts" || field.name == "refuses") && len(nonempty) > 0 && utf8.RuneCountInString(nonempty[0]) > NeighborFieldChars {
			warnings = append(warnings, fmt.Sprintf("neighbors see only the first %d characters of %s: put the main item first", NeighborFieldChars, field.name))
		}
	}
	return warnings
}

func containsIPAddress(value string) bool {
	for _, match := range ipv4Pattern.FindAllString(value, -1) {
		if is := parseIP(match); is {
			return true
		}
	}
	for _, match := range ipv6Pattern.FindAllString(value, -1) {
		if is := parseIP(match); is {
			return true
		}
	}
	return false
}

func parseIP(value string) bool {
	// A trailing colon is common sentence punctuation, but not part of the IP.
	return net.ParseIP(strings.TrimRight(value, ":")) != nil
}

func containsTokenLikeString(value string) bool {
	return tokenPattern.MatchString(value) || knownTokenPattern.MatchString(value) || jwtPattern.MatchString(value)
}

func containsAbsolutePath(value string) bool {
	if windowsPathPattern.MatchString(value) {
		return true
	}
	for _, field := range strings.Fields(value) {
		for _, part := range strings.Split(field, "=") {
			path := strings.Trim(part, `"'(){}[],;`)
			path = strings.TrimRight(path, ".:!?`>")
			if strings.HasPrefix(path, "/") {
				return true
			}
		}
	}
	return false
}
