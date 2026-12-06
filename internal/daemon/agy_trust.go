package daemon

import (
	"fmt"
	"os"
	"path/filepath"
)

// agyTrustDir holds one empty file per Antigravity conversation whose start
// trusted its folder. agy keeps the one-run setting for its own process only,
// and nothing else records the yes, so a resume after a restart would ask about
// the folder again. The marker lives in the state directory, so it survives a
// daemon or machine restart.
const agyTrustDir = "agy-trust"

// agyTrustPath is the marker of one conversation. It is empty when there is no
// state directory or the conversation ID is not a safe file name.
func agyTrustPath(stateDir, conversation string) string {
	if stateDir == "" || !safeMarkerPart(conversation) {
		return ""
	}
	return filepath.Join(stateDir, agyTrustDir, conversation)
}

// rememberAgyTrust records that the start of conversation trusted its folder.
func (d *Daemon) rememberAgyTrust(conversation string) error {
	p := agyTrustPath(d.cfg.StateDir, conversation)
	if p == "" {
		return fmt.Errorf("no trust marker for conversation %q", conversation)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, nil, 0o600)
}

// agyTrusted says whether the start of conversation trusted its folder. Any
// error reads as no, so a resume then leaves the question to agy.
func (d *Daemon) agyTrusted(conversation string) bool {
	p := agyTrustPath(d.cfg.StateDir, conversation)
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}
