package guidance

import (
	"strings"
	"testing"
)

func TestOwnerRequestOverridesStandingPreference(t *testing.T) {
	for _, variant := range []string{Claude, Other, Combined} {
		if !strings.Contains(Block(variant), "A direct request from the owner, or verified owner_words, overrides any standing preference.") {
			t.Errorf("%s guidance lacks owner precedence", variant)
		}
	}
}
