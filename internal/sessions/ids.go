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

// PiChildSQL matches the SDK helper sessions an older Pi extension registered
// as independent sessions: a background non-worker whose foreground session
// shares its process. The parent must be live now or have been seen after the
// child was created, and the child likewise.
const PiChildSQL = `s.harness = 'pi' AND s.mode = 'background' AND s.pid > 0 AND s.worker = ''
	AND EXISTS (SELECT 1 FROM sessions parent WHERE parent.node_id = s.node_id
		AND parent.harness = 'pi' AND parent.mode = 'foreground' AND parent.pid = s.pid
		AND (parent.online = 1 OR parent.last_seen >= s.created_at)
		AND (s.online = 1 OR s.last_seen >= parent.created_at))`
