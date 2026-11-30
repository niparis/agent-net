package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
)

// ctoSkillDir is the folder under the state folder that holds the CTO's
// built-in skill. It is in Claude Code's plugin form: Claude takes the folder
// as one --plugin-dir, and the harnesses that take a root of skill folders
// take <dir>/skills. Because the folder is local, a launch needs no gateway
// call and no copy in the skill archive.
const ctoSkillDir = "cto-skill"

// ctoSkillFolder writes the embedded agent-net-setup skill under the state
// folder and returns the plugin folder it made. A file whose content is
// already current is left alone, so a CTO start does not churn the folder.
func (d *Daemon) ctoSkillFolder() (string, error) {
	if d.cfg.StateDir == "" {
		return "", errors.New("no state folder")
	}
	removeOldCTOSkillCopies(d.cfg.StateDir)
	dir := filepath.Join(d.cfg.StateDir, ctoSkillDir)
	if err := ctoskill.Write(filepath.Join(dir, "skills", ctoskill.Name)); err != nil {
		return "", err
	}
	if err := writeCTOSkillPlugin(filepath.Join(dir, ".claude-plugin")); err != nil {
		return "", err
	}
	return dir, nil
}

// ensureCTOSkill is ctoSkillFolder for a caller that needs only the write.
func (d *Daemon) ensureCTOSkill() error {
	_, err := d.ctoSkillFolder()
	return err
}

// writeCTOSkillPlugin writes the Claude Code plugin manifest of the local
// skill folder. The version is a hash of the skill files, so a changed skill
// is a changed plugin.
func writeCTOSkillPlugin(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	version, err := ctoSkillVersion()
	if err != nil {
		return err
	}
	plugin, err := json.Marshal(map[string]string{"name": ctoskill.Name, "version": version})
	if err != nil {
		return err
	}
	return writeCTOSkillFile(filepath.Join(dir, "plugin.json"), plugin)
}

// ctoSkillVersion names the embedded skill's content. Two builds with the same
// files make the same version, and a changed file makes a new one.
func ctoSkillVersion() (string, error) {
	h := sha256.New()
	for _, name := range ctoskill.Names {
		data, err := ctoskill.File(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00", name)
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// writeCTOSkillFile writes data only when the file does not already hold it.
func writeCTOSkillFile(file string, data []byte) error {
	old, err := os.ReadFile(file)
	if err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(file, data, 0600)
}

// removeOldCTOSkillCopies deletes the copies that earlier builds wrote into the
// CTO's harness folders. The skill reaches each harness from the local folder
// now, so a copy there would be a second, unmanaged one.
func removeOldCTOSkillCopies(stateDir string) {
	for _, dir := range []string{
		filepath.Join(stateDir, "cto", "claude", ".claude", "skills", ctoskill.Name),
		filepath.Join(stateDir, "cto", ".claude", "skills", ctoskill.Name),
	} {
		_ = os.RemoveAll(dir)
	}
}
