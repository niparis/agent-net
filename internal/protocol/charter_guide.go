package protocol

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"
)

// CharterAttributeGuide explains one attribute for owners writing a charter.
// Charters are read by agents on every turn, so the whole charter should stay short.
type CharterAttributeGuide struct {
	Name    string
	Meaning string
	Reader  string
	Size    string
	Good    string
	Bad     string
}

var charterGuide = []CharterAttributeGuide{
	{Name: "purpose", Meaning: "What the project is.", Reader: "The owner on the Graph card and agents deciding whether the project fits a request.", Size: "one sentence, up to 160 characters", Good: "Generic document and evidence API for any client.", Bad: "A long inventory of endpoints, deployment hosts and access rules."},
	{Name: "maturity", Meaning: "Repo enum: experimental, early, growing, mature or critical.", Reader: "Agents choosing how much care, testing and review to use.", Size: "one line", Good: "growing", Bad: "growing because production runs on a box nobody else can reach."},
	{Name: "accepts", Meaning: "What work this project's agent takes on when other agents ask.", Reader: "Other agents deciding whether and how to request work.", Size: "at most 6 items, short phrases separated by semicolons or newlines", Good: "Bug fixes in retrieval; new generic endpoints; questions about the API", Bad: "Bearer-authenticated requests from 192.168.50.65 on /v1/search"},
	{Name: "refuses", Meaning: "What work the agent declines and where to redirect it.", Reader: "Other agents deciding what to request and where to send it.", Size: "at most 6 items, short phrases separated by semicolons or newlines", Good: "Client-specific endpoints; deploy changes (ask homelab)", Bad: "Reject work from the server on the home network; keep the session open."},
	{Name: "feature_requests", Meaning: "How an agent should raise an idea for new work.", Reader: "Agents with an idea that is not already in scope.", Size: "names and pointers", Good: "Propose generic additions with a reason; send client-specific ideas to the client project.", Bad: "List every endpoint proposal, requester, credential and rollout step."},
	{Name: "escalate", Meaning: "What the agent must bring to the owner or its architect.", Reader: "The project agent deciding when and how to ask for a decision.", Size: "at most 6 items, short phrases separated by semicolons or newlines", Good: "Breaking API changes: bring options and a recommendation to the owner.", Bad: "Ask the owner about every small fix, and say which server holds the data."},
	{Name: "maturity_note", Meaning: "Optional one-line explanation of repo maturity.", Reader: "Agents choosing care and review.", Size: "one line", Good: "Core API is stable; integrations change.", Bad: "Full release history."},
	{Name: "rules", Meaning: "Taste and house rules, at any level. The code never interprets them.", Reader: "Agents working here.", Size: "short free text", Good: "Use plain English.", Bad: "A full runbook."},
	{Name: "work_mode", Meaning: "Who writes code: workers_code (the session prefers agent-net workers for code, and writes it itself when its lead or the owner asks or when that is plainly better) or on_request (the default when unset: hand a task to a worker only when the owner asks).", Reader: "The session of this project, read in its per-turn charter only when it is not the default.", Size: "one value", Good: "workers_code", Bad: "Use workers for the big tasks."},
}

var (
	ipv4Pattern        = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	ipv6Pattern        = regexp.MustCompile(`(?i)(?:[0-9a-f]{0,4}:){2,7}[0-9a-f]{0,4}(?:%[a-z0-9_.-]+)?`)
	tokenPattern       = regexp.MustCompile(`(?i)\b(?:bearer\s+|(?:token|api[_-]?key|access[_-]?token|secret|password)\s*[:=]\s*)[a-z0-9._~+/=-]{8,}`)
	knownTokenPattern  = regexp.MustCompile(`(?i)\b(?:sk|gh[pousr]|github_pat|glpat|xox[baprs]|npm|pypi|akia)[_-][a-z0-9_-]{12,}\b`)
	jwtPattern         = regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\b`)
	windowsPathPattern = regexp.MustCompile(`(?i)(?:^|[\s="'(])(?:[a-z]:\\|\\\\)[^\s,;]+`)
)

// CharterGuide returns the guidance in attribute order. The returned slice is
// a copy so callers cannot change the shared guide.
func CharterGuide() []CharterAttributeGuide {
	return append([]CharterAttributeGuide(nil), charterGuide...)
}

// CharterGuideFor returns the guidance for one named attribute.
func CharterGuideFor(name string) (CharterAttributeGuide, bool) {
	for _, guide := range charterGuide {
		if guide.Name == name {
			return guide, true
		}
	}
	return CharterAttributeGuide{}, false
}

// CharterGuideText describes every field, including its reader, size and
// examples from the shared protocol guide.
func CharterGuideText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Budget about 1200 characters (~300 tokens) for the whole charter because the project's agent reads it every turn. Neighbors see only the first %d characters of accepts and refuses, so put the most important item first, in a few words.\n", NeighborFieldChars)
	for i, guide := range charterGuide {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s: %s Read by %s Size: %s. Good: %q Bad: %q.", guide.Name, guide.Meaning, guide.Reader, guide.Size, guide.Good, guide.Bad)
	}
	return b.String()
}

// CharterValueWarning advises about a value that is too detailed for a
// per-turn charter. It never rejects or changes the value.
func CharterValueWarning(attr, value string) string {
	guide, ok := CharterGuideFor(attr)
	if !ok || value == "" {
		return ""
	}
	if !containsIPAddress(value) && !containsTokenLikeString(value) && !containsAbsolutePath(value) {
		return ""
	}
	return fmt.Sprintf("too long/too detailed for a charter: keep it to %s; put detail in AGENTS.md", guide.Size)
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
