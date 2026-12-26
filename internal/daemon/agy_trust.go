package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// agyHomeExists reports whether ~/.gemini exists for the current user.
func agyHomeExists() bool {
	_, err := os.Stat(filepath.Join(home(), ".gemini"))
	return err == nil
}

func readAgySettingsJSON(raw []byte) (map[string]json.RawMessage, []string, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return nil, nil, errors.New("invalid Antigravity settings")
	}
	var ws []string
	if v, ok := root["trustedWorkspaces"]; ok && len(v) > 0 && string(v) != "null" {
		if err := json.Unmarshal(v, &ws); err != nil {
			return nil, nil, errors.New("invalid Antigravity trustedWorkspaces")
		}
	}
	return root, ws, nil
}

// agyWorkspaceTrusted reports whether dir is listed in agy's trustedWorkspaces.
func agyWorkspaceTrusted(dir string) (bool, error) {
	if !filepath.IsAbs(dir) {
		return false, errors.New("Antigravity trust path must be absolute")
	}
	raw, err := os.ReadFile(agyUserSettingsPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, ws, err := readAgySettingsJSON(raw)
	if err != nil {
		return false, err
	}
	return slices.Contains(ws, dir), nil
}

// changeAgyTrustedWorkspace adds or removes dir in
// ~/.gemini/antigravity-cli/settings.json trustedWorkspaces without touching
// any other key. The write is atomic and refuses malformed files untouched.
func changeAgyTrustedWorkspace(dir string, set bool) error {
	if !filepath.IsAbs(dir) {
		return errors.New("Antigravity trust path must be absolute")
	}
	path := agyUserSettingsPath()
	mode := os.FileMode(0o600)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !set {
			return nil
		}
		raw = []byte(`{}`)
	} else if err != nil {
		return err
	} else if info, statErr := os.Stat(path); statErr == nil {
		mode = info.Mode().Perm()
	}
	root, ws, err := readAgySettingsJSON(raw)
	if err != nil {
		return err
	}
	if set {
		if slices.Contains(ws, dir) {
			return nil
		}
		ws = append(ws, dir)
	} else {
		filtered := slices.DeleteFunc(slices.Clone(ws), func(s string) bool { return s == dir })
		if len(filtered) == len(ws) {
			return nil
		}
		ws = filtered
	}
	if len(ws) == 0 {
		delete(root, "trustedWorkspaces")
	} else {
		b, err := json.Marshal(ws)
		if err != nil {
			return err
		}
		root["trustedWorkspaces"] = b
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
