package gateway

import "sync"

// seenLog writes a condition's log line when its text starts or changes, not
// on every pass that still finds it. The caller passes the keys it sees now to
// keep, so a condition that clears and comes back is written again.
type seenLog struct {
	mu   sync.Mutex
	last map[string]string
}

// line reports whether key's text is new or different from the last one, and
// records it.
func (l *seenLog) line(key, text string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]string{}
	}
	if was, ok := l.last[key]; ok && was == text {
		return false
	}
	l.last[key] = text
	return true
}

// keep forgets every key that is not in seen.
func (l *seenLog) keep(seen map[string]bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key := range l.last {
		if !seen[key] {
			delete(l.last, key)
		}
	}
}
