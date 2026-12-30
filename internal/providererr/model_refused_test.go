package providererr

import "testing"

// Only an error that names the model as the fault ends a start. An error about
// the account, a limit or the network can pass, so the session stays.
func TestModelRefused(t *testing.T) {
	for text, want := range map[string]bool{
		"There's an issue with the selected model (claude-opus-5-6:high). It may not exist or you may not have access to it.": true,
		"404 model_not_found":                                                true,
		"API Error: Connection lost mid-response.":                           false,
		"You've hit your session limit":                                      false,
		"Your organization does not have access to Claude. Please login":     false,
		"API Error: 404 The file you referenced may not exist":               false,
		"Selected model is at capacity. Please try a different model. (429)": false,
	} {
		if got := ModelRefused(text); got != want {
			t.Errorf("ModelRefused(%q) = %v, want %v", text, got, want)
		}
	}
}
