package gateway

import (
	"encoding/json"
	"github.com/niparis/agent-net/internal/protocol"
)

// keepWaitSince keeps the start of a wait that a daemon reports again, for
// example after it restarted: the same kind and text is the same wait.
func keepWaitSince(stored string, w *protocol.Waiting) {
	if stored == "" || w == nil {
		return
	}
	var old protocol.Waiting
	if json.Unmarshal([]byte(stored), &old) != nil {
		return
	}
	if old.Kind == w.Kind && old.Text == w.Text && old.Since > 0 && (w.Since == 0 || old.Since < w.Since) {
		w.Since = old.Since
	}
}
