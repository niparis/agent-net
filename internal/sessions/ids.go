package sessions

import "strings"

// ValidSessionID says whether id has the shape of a session ID.
func ValidSessionID(id string) bool {
	if !strings.HasPrefix(id, "s_") || len(id) < 4 || len(id) > 40 {
		return false
	}
	for _, c := range id[2:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}
