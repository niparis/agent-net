package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// The sidebar of agent-net's herdr session. herdr draws a workspace and tab
// sidebar that repeats the session list agent-net already shows. herdr reads
// its config from HERDR_CONFIG_PATH, so agent-net gives its own server a copy
// of the owner's config with the sidebar collapsed. The owner's config and
// his own servers are never changed.

// herdrSidebarSetting is the herdr [ui] key that hides the sidebar. herdr
// versions without it are started as they are.
const herdrSidebarSetting = "sidebar_collapsed_mode"

// herdrOwnConfigPath is the config.toml that herdr reads for the owner's own
// servers, following herdr's own rules: HERDR_CONFIG_PATH, then the XDG config
// folder.
func herdrOwnConfigPath() (string, error) {
	if p := os.Getenv("HERDR_CONFIG_PATH"); p != "" {
		return p, nil
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "herdr", "config.toml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "herdr", "config.toml"), nil
}

// agentNetHerdrConfig writes agent-net's own herdr config into the state
// folder and returns its path. It is the owner's config, copied as it is
// (keybindings and the rest) with the sidebar settings set in [ui]. A missing
// owner config gives a file with only those settings. The copy is rewritten
// each time agent-net starts its herdr server, so a later change to the
// owner's config reaches the next start.
func agentNetHerdrConfig(ownerPath string) (string, error) {
	raw, err := os.ReadFile(ownerPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	cfg := map[string]any{}
	if len(raw) > 0 {
		if err := toml.Unmarshal(raw, &cfg); err != nil {
			return "", fmt.Errorf("herdr config %s does not parse: %w", ownerPath, err)
		}
	}
	ui := map[string]any{}
	if v, present := cfg["ui"]; present {
		table, ok := v.(map[string]any)
		if !ok {
			return "", fmt.Errorf("herdr config %s has a ui setting that is not a table", ownerPath)
		}
		ui = table
	}
	ui["sidebar_start_collapsed"] = true
	ui[herdrSidebarSetting] = "hidden"
	cfg["ui"] = ui
	body, err := toml.Marshal(cfg)
	if err != nil {
		return "", err
	}
	path := agentNetHerdrConfigPath()
	// Enter asks for this file each time. Leave it alone when it is right, so
	// a read of a hot path writes nothing.
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, body) {
		return path, nil
	}
	if err := writeHerdrStateFile(path, body, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// agentNetHerdrConfigPath is where agent-net keeps its herdr config.
func agentNetHerdrConfigPath() string {
	return filepath.Join(StateDir(), "herdr", "agent-net-config.toml")
}

// writeHerdrStateFile replaces a file of agent-net's herdr folder in one step,
// so a herdr that reads it never sees half a file.
func writeHerdrStateFile(path string, body []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// herdrHasSidebarSetting says whether bin is a herdr that knows the sidebar
// setting. `herdr --default-config` prints herdr's defaults and reaches no
// server. Enter asks on every open and the answer only changes with the
// binary, so it is cached per path and re-asked when the file's size or
// modification time changes (an upgrade). No lock is held while herdr runs.
func herdrHasSidebarSetting(bin string) bool {
	st, statErr := os.Stat(bin)
	key := herdrProbeKey{size: -1}
	if statErr == nil {
		key = herdrProbeKey{size: st.Size(), mtime: st.ModTime().UnixNano()}
	}
	herdrProbeMu.Lock()
	hit, ok := herdrProbes[bin]
	herdrProbeMu.Unlock()
	if ok && statErr == nil && hit.key == key {
		return hit.has
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--default-config")
	cmd.Env = herdrCleanEnv()
	out, err := cmd.Output()
	has := err == nil && bytes.Contains(out, []byte(herdrSidebarSetting))
	// A failed run is not cached: it may be a passing fault.
	if err == nil && statErr == nil {
		herdrProbeMu.Lock()
		herdrProbes[bin] = herdrProbe{key: key, has: has}
		herdrProbeMu.Unlock()
	}
	return has
}

type herdrProbeKey struct{ size, mtime int64 }

type herdrProbe struct {
	key herdrProbeKey
	has bool
}

var (
	herdrProbeMu sync.Mutex
	herdrProbes  = map[string]herdrProbe{}
)

// agentNetHerdrServerEnv is the environment of agent-net's herdr server. It
// points HERDR_CONFIG_PATH at agent-net's copy of the config when this herdr
// knows the sidebar setting. Otherwise the server starts as herdr starts it,
// and the daemon log says why.
func (d *Daemon) agentNetHerdrServerEnv(bin string) []string {
	env := herdrCleanEnv()
	owner, err := herdrOwnConfigPath()
	path, reason := agentNetHerdrConfigFor(bin, owner, err)
	if reason == "" {
		return append(env, "HERDR_CONFIG_PATH="+path)
	}
	if d.log != nil {
		d.Logf("agent-net's herdr server opens with its sidebar shown: %s", reason)
	}
	return env
}

// agentNetClientConfigArg is the `env` argument that gives a herdr client of
// agent-net's own server agent-net's config, or nothing when this herdr cannot
// use it. The log says why the sidebar then shows.
func (d *Daemon) agentNetClientConfigArg(bin string) []string {
	if bin == "" {
		return nil
	}
	owner, err := herdrOwnConfigPath()
	path, reason := agentNetHerdrConfigFor(bin, owner, err)
	if reason != "" {
		d.herdrLogf("agent-net's herdr window opens with its sidebar shown: %s", reason)
		return nil
	}
	return []string{"HERDR_CONFIG_PATH=" + path}
}

// agentNetHerdrConfigFor writes agent-net's herdr config and returns its path,
// or a reason when this herdr cannot use it. ownerErr is the error of finding
// the owner's config.
func agentNetHerdrConfigFor(bin, owner string, ownerErr error) (path, reason string) {
	if !herdrHasSidebarSetting(bin) {
		return "", fmt.Sprintf("herdr at %s has no %s setting", bin, herdrSidebarSetting)
	}
	if ownerErr != nil {
		return "", ownerErr.Error()
	}
	path, err := agentNetHerdrConfig(owner)
	if err != nil {
		return "", err.Error()
	}
	return path, ""
}
