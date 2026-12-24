package protocol

import (
	"math"
	"time"
)

// DefaultContextLimit is the context window of every Claude model, in tokens.
// It is the window of the current models. An older model with a smaller window
// fills it late, so its compaction comes late too.
const DefaultContextLimit int64 = 1_000_000

// ContextFill is the rounded percentage of a context window that tokens fill.
// The boolean is false when either number is unknown.
func ContextFill(tokens, limit int64) (int, bool) {
	if tokens <= 0 || limit <= 0 {
		return 0, false
	}
	return int(math.Round(float64(tokens) / float64(limit) * 100)), true
}

// CacheWindow is the provider's prompt cache lifetime. The "default" key
// covers providers without their own entry.
func CacheWindow(windows map[string]int64, provider string) time.Duration {
	if seconds := windows[provider]; seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if seconds := windows["default"]; seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return 5 * time.Minute
}

// cacheIdleMarginShare is the part of the prompt cache window kept as headroom
// before the idle trigger fires, so a compaction finishes before the cache
// expires. A tenth is the 30 seconds a 5-minute OpenCode cache has always used
// and 6 minutes of Claude Code's hour.
const cacheIdleMarginShare = 10

// CacheIdleAfter is how long a session must be idle before the idle trigger
// fires: the provider's cache window minus the margin above. For the shipped
// settings a Claude Code session compacts after 54 minutes idle and an
// OpenCode session after 4 minutes 30 seconds.
func CacheIdleAfter(windows map[string]int64, provider string) time.Duration {
	window := CacheWindow(windows, provider)
	return window - window/cacheIdleMarginShare
}
