package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/niparis/agent-net/internal/protocol"
)

// reportLeadFolders tells the gateway which offline lead sessions of this
// machine lost their folder, so it can move their lead. Only this machine can
// look. It runs once per connect, outside any lock: a folder on a slow mount
// delays nothing else.
func (d *Daemon) reportLeadFolders(ctx context.Context, leads []protocol.OfflineLead) {
	gone := leadFolderChanges(leads)
	if len(gone) == 0 {
		return
	}
	if _, err := d.call(ctx, "session.lead_folders", protocol.LeadFolders{Gone: gone}); err != nil {
		d.Logf("report lead folders: %v", err)
	}
}

// leadFolderChanges looks at the folder of each lead and returns the answers
// that differ from what the gateway holds. A path that is not there, or is no
// folder any more, is gone. Any other error says nothing, so it changes
// nothing.
func leadFolderChanges(leads []protocol.OfflineLead) map[string]bool {
	out := map[string]bool{}
	for _, lead := range leads {
		if !filepath.IsAbs(lead.Cwd) {
			continue
		}
		info, err := os.Stat(lead.Cwd)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if gone := err != nil || !info.IsDir(); gone != lead.FolderGone {
			out[lead.SessionID] = gone
		}
	}
	return out
}
