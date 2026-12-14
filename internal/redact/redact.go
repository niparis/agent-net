// Package redact hides secrets in text that is about to leave a machine or be
// shown: the command lines of processes and the text of a session.
//
// It is a best-effort filter for the common shapes of a secret. It cannot
// know every secret, so the callers keep the text short and send it only when
// the owner asks.
package redact

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mask replaces a secret.
const Mask = "[REDACTED]"

var (
	// Whole tokens with a known prefix.
	tokenPatterns = []tokenPattern{
		{regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{16,}`), []string{"sk-"}},                                                      // OpenAI, Anthropic and look-alikes
		{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`), []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}},                 // GitHub tokens
		{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`), []string{"github_pat_"}},                                        // GitHub fine-grained tokens
		{regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA)[0-9A-Z]{16}\b`), []string{"AKIA", "ASIA", "AGPA", "AIDA", "AROA"}}, // AWS access key IDs
		{regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9\-]{10,}`), []string{"xox"}},                                               // Slack
		{regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}\b`), []string{"AIza"}},                                                   // Google API keys
		{regexp.MustCompile(`\bglpat-[A-Za-z0-9_\-]{20,}`), []string{"glpat-"}},                                                // GitLab
		{regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}`), []string{"eyJ"}},               // JWT
	}
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	// Authorization headers and bearer tokens.
	authHeader = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?)(?:(?:bearer|basic|token)\s+)?([^\s"',;]+)`)
	bearer     = regexp.MustCompile(`(?i)(\bbearer\s+)([A-Za-z0-9._~+/=\-]{8,})`)
	// user:password@ inside a URL.
	urlCreds = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.\-]*://[^\s/:@]*:)([^\s/@]+)(@)`)
	// name=value, name: value and "name": "value" where the name ends in a
	// word that says "secret". The name may carry a prefix such as MY_APP_.
	keyValue = regexp.MustCompile(`(?i)(\b[a-z0-9_.\-]*(?:api[_\-]?key|apikey|access[_\-]?key|private[_\-]?key|secret|token|passw(?:or)?d|passwd|pwd|credentials?|auth|key)["']?\s*[=:]\s*)("[^"\n]*"|'[^'\n]*'|[^\s"',;&)}\]]+)`)
	// A flag whose name says "secret", with its value after = or a space.
	secretFlag = regexp.MustCompile(`(?i)(\s--?[a-z0-9\-]*(?:password|passwd|token|secret|api-?key|apikey|auth|credential)[a-z0-9\-]*)(=|\s+)(\S+)`)
)

type tokenPattern struct {
	re       *regexp.Regexp
	prefixes []string
}

// The name-based rules above capture the value in a group, so HoldsSecret can
// test the value (see holds.go). The group numbers are listed there.

// Secrets returns s with the secrets it can recognise replaced by Mask.
func Secrets(s string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "-----BEGIN ") {
		s = privateKey.ReplaceAllString(s, Mask)
	}
	if containsFold(s, "authorization") {
		s = authHeader.ReplaceAllString(s, "${1}"+Mask)
	}
	if containsFold(s, "bearer") {
		s = bearer.ReplaceAllString(s, "${1}"+Mask)
	}
	if strings.Contains(s, "://") {
		s = urlCreds.ReplaceAllString(s, "${1}"+Mask+"${3}")
	}
	if strings.ContainsAny(s, "=:") && containsSensitiveName(s) {
		s = keyValue.ReplaceAllString(s, "${1}"+Mask)
	}
	if strings.Contains(s, "-") && containsSensitiveName(s) {
		s = strings.TrimPrefix(secretFlag.ReplaceAllString(" "+s, "${1}${2}"+Mask), " ")
	}
	for _, pattern := range tokenPatterns {
		if tokenPatternMayMatch(s, pattern) {
			s = pattern.re.ReplaceAllString(s, Mask)
		}
	}
	return s
}

func containsSensitiveName(s string) bool {
	for _, word := range [...]string{"api_key", "api-key", "apikey", "access_key", "access-key", "private_key", "private-key", "secret", "token", "password", "passwd", "pwd", "credential", "auth", "key"} {
		if containsFold(s, word) {
			return true
		}
	}
	return false
}

// containsFold follows the same Unicode simple-fold equivalence as (?i) in
// the regular expressions, without allocating a lowercased copy of the input.
func containsFold(s, literal string) bool {
	want := []rune(literal)
	for start := 0; start < len(s); {
		first, size := utf8.DecodeRuneInString(s[start:])
		if foldEqual(first, want[0]) {
			pos := start + size
			matched := true
			for _, expected := range want[1:] {
				if pos >= len(s) {
					matched = false
					break
				}
				r, width := utf8.DecodeRuneInString(s[pos:])
				if !foldEqual(r, expected) {
					matched = false
					break
				}
				pos += width
			}
			if matched {
				return true
			}
		}
		start += size
	}
	return false
}

func foldEqual(a, b rune) bool {
	if a == b {
		return true
	}
	for r := unicode.SimpleFold(b); r != b; r = unicode.SimpleFold(r) {
		if a == r {
			return true
		}
	}
	return false
}

func tokenPatternMayMatch(s string, pattern tokenPattern) bool {
	if len(pattern.prefixes) == 0 {
		return true
	}
	for _, prefix := range pattern.prefixes {
		if strings.Contains(s, prefix) {
			return true
		}
	}
	return false
}

// SecretsWithEnv masks known token values and plan environment values before
// applying the usual secret patterns. Values shorter than eight characters are skipped.
func SecretsWithEnv(text string, env map[string]string) string {
	values := []string{os.Getenv("AGENT_NET_CODEX_TOKEN"), os.Getenv("OPENCODE_SERVER_PASSWORD")}
	for _, value := range env {
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		if utf8.RuneCountInString(value) >= 8 {
			text = strings.ReplaceAll(text, value, Mask)
		}
	}
	return Secrets(text)
}

// ArgvWithEnv masks secret flag values before arguments are quoted for a log.
func ArgvWithEnv(argv []string, env map[string]string) []string {
	out := make([]string, len(argv))
	maskNext := false
	for i, arg := range argv {
		if maskNext {
			out[i] = Mask
			maskNext = false
			continue
		}
		name, _, hasValue := strings.Cut(arg, "=")
		flag := secretFlag.MatchString(" " + name + " x")
		if hasValue && (flag || keyValue.MatchString(name+"=x")) {
			out[i] = SecretsWithEnv(name, env) + "=" + Mask
			continue
		}
		out[i] = SecretsWithEnv(arg, env)
		maskNext = !hasValue && flag
	}
	return out
}

// SecretValues returns s with the values that look like secrets replaced by
// Mask. Unlike Secrets it keeps an ordinary word after a name, so a line such
// as "token: nodes" keeps the token's scope readable while a token value is
// masked. Use it where the text must stay useful to a reader, such as the full
// read of an ask.
func SecretValues(s string) string {
	if s == "" {
		return s
	}
	s = privateKey.ReplaceAllString(s, Mask)
	s = authHeader.ReplaceAllString(s, "${1}"+Mask)
	s = bearer.ReplaceAllString(s, "${1}"+Mask)
	s = urlCreds.ReplaceAllString(s, "${1}"+Mask+"${3}")
	s = keyValue.ReplaceAllStringFunc(s, func(m string) string {
		sub := keyValue.FindStringSubmatch(m)
		if len(sub) > 2 && looksLikeSecret(sub[2]) {
			return sub[1] + Mask
		}
		return m
	})
	s = strings.TrimPrefix(secretFlag.ReplaceAllStringFunc(" "+s, func(m string) string {
		sub := secretFlag.FindStringSubmatch(m)
		if len(sub) > 3 && looksLikeSecret(sub[3]) {
			return sub[1] + sub[2] + Mask
		}
		return m
	}), " ")
	for _, pattern := range tokenPatterns {
		if tokenPatternMayMatch(s, pattern) {
			s = pattern.re.ReplaceAllString(s, Mask)
		}
	}
	return s
}

// ArgsLen is how many characters of a command line are kept.
const ArgsLen = 80

// Args makes a command line safe to show: secrets are masked (also the value
// of a flag like --token abc), control characters become spaces and the
// result is cut to ArgsLen characters. Masking comes before cutting, so a cut
// can never leave half a secret.
func Args(s string) string { return ArgsN(s, ArgsLen) }

// ArgsN is Args with a different length: it cuts to n characters.
func ArgsN(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = Secrets(s)
	s = secretFlag.ReplaceAllString(" "+s, "${1}${2}"+Mask)
	s = strings.Join(strings.Fields(s), " ")
	return Cut(s, n)
}

// Cut returns the first n characters of s (not bytes).
func Cut(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}
