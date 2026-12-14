package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/niparis/agent-net/internal/harnesses"
)

// FindHerdr returns the herdr binary the daemon would use when the node
// configuration names no path. Setup uses it so a new machine gets herdr in the
// same places the daemon looks: PATH, the usual install folders, ~/.local/bin
// and the login shell's PATH.
func FindHerdr(configured string) (string, error) {
	bin, looked, _ := findHerdrPath(configured, harnesses.Options{})
	if bin == "" {
		return "", fmt.Errorf("herdr not found (looked in: %s; login shell PATH)", strings.Join(looked, string(os.PathListSeparator)))
	}
	return bin, nil
}

// findHerdrPath is the executable search shared by the daemon and setup. It
// returns the path, the places it looked for the error message, and the
// ~/.local/bin path the daemon logs when another copy was selected.
func findHerdrPath(configured string, opts harnesses.Options) (string, []string, string) {
	const name = "herdr"
	if opts.PATH != "" && opts.PATH != os.Getenv("PATH") {
		opts.PATH += string(os.PathListSeparator) + os.Getenv("PATH")
	}
	dirs := opts.Dirs
	if dirs == nil {
		dirs = harnesses.DefaultDirs(opts.Home)
	}
	home := opts.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	local := filepath.Join(home, ".local", "bin", name)
	opts.Dirs = append(append([]string{}, dirs...), filepath.Dir(local))
	// Capture the search directories while reusing Executable's login
	// shell lookup. The PATH fallback and default folders remain visible too.
	looked := []string{opts.PATH}
	if opts.PATH == "" {
		looked[0] = os.Getenv("PATH")
	}
	looked = append(looked, opts.Dirs...)
	login := opts.LoginShellPATH
	if login != nil {
		opts.LoginShellPATH = func(ctx context.Context) string {
			path := login(ctx)
			looked = append(looked, path)
			return path
		}
	}
	bin := configured
	if !filepath.IsAbs(bin) || !isExecutable(bin) {
		bin = harnesses.Executable(context.Background(), name, opts)
	}
	return bin, looked, local
}

// herdrAllowed is asked about every herdr the daemon resolves, before it is
// run. It allows all of them. The tests of this package replace it, so that no
// test reaches the machine's own herdr.
var herdrAllowed = func(*Daemon, string) bool { return true }

// lookupHerdrBinary uses the harness search, including the login shell's primary
// copy. Record the choice and any local fallback in the daemon log.
//
// The search runs the login shell and `herdr --version`, so no lock is held for
// it. Lookups that race each search, and either result will do.
func (d *Daemon) lookupHerdrBinary() (string, error) {
	const name = "herdr"
	d.binaryMu.Lock()
	cached, generation := d.binaryPaths[name], d.binaryGeneration
	d.binaryMu.Unlock()
	if cached != "" && isExecutable(cached) {
		return cached, nil
	}
	configured := d.cfg.HarnessPaths[name]
	var opts harnesses.Options
	if d.cfg.HarnessSearch != nil {
		opts = *d.cfg.HarnessSearch
	}
	bin, looked, local := findHerdrPath(configured, opts)
	if bin != "" && !herdrAllowed(d, bin) {
		bin = ""
	}
	how := "harness search, login shell preferred"
	if bin != "" && bin != configured {
		if newest := d.newestHerdr(bin, looked); newest != bin {
			bin, how = newest, "the newest installed"
		}
	}
	if bin == "" {
		return "", fmt.Errorf("%s not found (looked in: %s; login shell PATH)", name, strings.Join(looked, string(os.PathListSeparator)))
	}
	if d.cacheBinary(name, bin, generation) && d.log != nil {
		d.Logf("%s binary: %s (%s)", name, bin, how)
		if isExecutable(local) {
			selected, _ := filepath.EvalSymlinks(bin)
			other, _ := filepath.EvalSymlinks(local)
			if selected != other {
				d.Logf("%s other installation: %s (using %s)", name, local, bin)
			}
		}
	}
	return bin, nil
}

// cacheBinary keeps the choice of a search that began at generation, unless a
// choice was forgotten since: an install may have changed what there is to
// find. It reports whether the choice differs from the last one logged.
func (d *Daemon) cacheBinary(name, bin string, generation int) bool {
	d.binaryMu.Lock()
	defer d.binaryMu.Unlock()
	if generation != d.binaryGeneration {
		return false
	}
	if d.binaryPaths == nil {
		d.binaryPaths = make(map[string]string)
	}
	d.binaryPaths[name] = bin
	if d.binaryLogged == nil {
		d.binaryLogged = make(map[string]string)
	}
	changed := d.binaryLogged[name] != bin
	d.binaryLogged[name] = bin
	return changed
}

// newestHerdr is the newest herdr in the folders searched, or bin when none is
// newer. The installer puts its copy in ~/.local/bin, which may come after a
// package manager's older one (herdr_update.go).
func (d *Daemon) newestHerdr(bin string, looked []string) string {
	first, _ := filepath.EvalSymlinks(bin)
	version := ""
	for _, entry := range looked {
		for _, dir := range filepath.SplitList(entry) {
			other := filepath.Join(dir, "herdr")
			if !filepath.IsAbs(dir) || !isExecutable(other) {
				continue
			}
			if real, _ := filepath.EvalSymlinks(other); real == first {
				continue
			}
			// Asked only when there is a second copy to compare with. A herdr
			// that gives no version cannot be compared: keep it.
			if version == "" {
				if version = d.herdrVersion(bin); version == "" {
					return bin
				}
			}
			if !herdrAllowed(d, other) {
				continue
			}
			if found := d.herdrVersion(other); herdrOlder(version, found) {
				bin, version = other, found
			}
		}
	}
	return bin
}

// forgetBinary drops the cached choice, so the next lookup searches again.
func (d *Daemon) forgetBinary(name string) {
	d.binaryMu.Lock()
	defer d.binaryMu.Unlock()
	d.binaryGeneration++
	delete(d.binaryPaths, name)
}

// invalidateBinary makes the next lookup refresh a failed executable. Keep the
// logged choice so rediscovering the same path does not repeat the log message.
func (d *Daemon) invalidateBinary(name, path string) {
	d.binaryMu.Lock()
	defer d.binaryMu.Unlock()
	if d.binaryPaths[name] == path {
		delete(d.binaryPaths, name)
	}
}
