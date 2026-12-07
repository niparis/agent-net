package daemon

import (
	"errors"
	"os"
	"sync"
)

// errFolderMissing is what a loop logs for a registered project whose folder
// is gone from disk.
var errFolderMissing = errors.New("the folder does not exist")

// folderMissing reports whether nothing is on disk at path. Other stat errors
// are not a missing folder and keep their own log lines.
func folderMissing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

// missingFolders remembers, for one loop, which registered folders its last
// pass found missing. A loop logs a folder when it goes missing and again when
// it comes back, not on every pass.
type missingFolders struct {
	mu  sync.Mutex
	set map[string]bool
}

// change records what this pass found for path. It reports whether that
// differs from the last pass.
func (m *missingFolders) change(path string, missing bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.set == nil {
		m.set = make(map[string]bool)
	}
	if m.set[path] == missing {
		return false
	}
	if missing {
		m.set[path] = true
	} else {
		delete(m.set, path)
	}
	return true
}
