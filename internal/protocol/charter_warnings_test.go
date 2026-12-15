package protocol

import (
	"strings"
	"testing"
)

func TestCharterValueWarningForTooDetailedValues(t *testing.T) {
	for _, value := range []string{
		"Reach 192.168.50.65 for the service",
		"Reach 2001:db8::1 for the service",
		"Use bearer sk-abcdefghijklmnopqrstuvwxyz123456",
		"Read /home/project/private/config",
		"Read /private",
		"AGENT_NET_CONFIG_DIR=/private",
	} {
		warning := CharterValueWarning("rules", value)
		if !strings.Contains(warning, "too long/too detailed for a charter") || !strings.Contains(warning, "keep it to "+charterSizeHints["rules"]) || !strings.Contains(warning, "put detail in AGENTS.md") {
			t.Errorf("warning for %q = %q", value, warning)
		}
	}
	for _, value := range []string{"quota-axi, gateway and cogforge", "Read the service's setup guide"} {
		if warning := CharterValueWarning("rules", value); warning != "" {
			t.Errorf("unexpected warning for %q: %q", value, warning)
		}
	}
	if warning := CharterValueWarning("unknown", "value"); warning != "" {
		t.Errorf("unexpected warning for unknown attribute: %q", warning)
	}
}

func TestCharterBudgetWarnings(t *testing.T) {
	cases := []struct {
		name    string
		charter Charter
		want    string
	}{
		{"total", Charter{Rules: strings.Repeat("é", 1201)}, "the whole charter exceeds 1200 characters: the project's agent reads it every turn"},
		{"purpose", Charter{Purpose: strings.Repeat("a", 161)}, "purpose exceeds 160 characters: the owner reads it on the Graph card"},
		{"items", Charter{Escalate: "a;b;c;d;e;f\ng"}, "escalate has more than 6 items: use short categories so the agent can scan them"},
		{"first", Charter{Accepts: strings.Repeat("a", 41) + "; b"}, "neighbors see only the first 40 characters of accepts: put the main item first"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(CharterWarnings(tc.charter), "\n"); !strings.Contains(got, tc.want) {
				t.Fatalf("warnings = %q, want %q", got, tc.want)
			}
		})
	}
	if got := CharterWarnings(Charter{Purpose: strings.Repeat("a", 160), Refuses: "a;b;c;d;e;f", Rules: strings.Repeat("n", 201)}); len(got) != 0 {
		t.Fatalf("unexpected warnings: %v", got)
	}
}
