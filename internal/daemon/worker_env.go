package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/settings"
)

// The environment a worker's tools need to work (friction reports of
// 2026-11-18). The daemon service starts with a minimal PATH, and a worker's
// folders are writable only inside its own worktree, so without this a worker
// loses time on a program that is not found, a cache it cannot write, a TLS
// error, and two workers that bind the same fixed port.

// macGitName is the folder inside the state folder that holds one link, to the
// real git of a Mac.
const macGitName = "mac-git"

// workerPortCount is how many ports each worker owns from WORKER_PORT_BASE.
const workerPortCount = 100

// The pool of port ranges is below every OS's ephemeral range (Linux starts at
// 32768, macOS at 49152), so a range cannot collide with a port the OS picks.
const (
	workerPortFirst = 20000
	workerPortLast  = 29999
)

// workerEnvState is what the daemon finds out once and reuses for every start.
type workerEnvState struct {
	loginOnce sync.Once
	loginPath string
	caOnce    sync.Once
	caBundle  string
	gitOnce   sync.Once
	gitDir    string
}

// loginPATH is the PATH of the owner's login shell, found once per daemon
// start (the lookup of harnesses.Executable, which a test replaces through
// Config.HarnessSearch). A service manager starts the daemon with a short PATH
// that lacks /opt/homebrew/bin, ~/.local/go/bin and the folders a shell
// profile adds. It is "" when the shell cannot tell.
func (d *Daemon) loginPATH() string {
	d.workerEnvState.loginOnce.Do(func() {
		lookup := harnesses.LoginShellPATH
		if d.cfg.HarnessSearch != nil && d.cfg.HarnessSearch.LoginShellPATH != nil {
			lookup = d.cfg.HarnessSearch.LoginShellPATH
		}
		begin := time.Now()
		path := lookup(context.Background())
		d.workerEnvState.loginPath = path
		d.Logf("worker env: login shell PATH read in %s (%d entries)", time.Since(begin).Round(time.Millisecond), len(filepath.SplitList(path)))
	})
	return d.workerEnvState.loginPath
}

// workerSearchPATH is the PATH a worker's processes get: the daemon's PATH with
// the entries of the login shell that it lacks, then the per-user tool folders
// that exist and are still missing.
func (d *Daemon) workerSearchPATH() string {
	return workerToolPATH(mergePATH(os.Getenv("PATH"), d.loginPATH()))
}

// sessionSearchPATH keeps the login shell's program order for owner sessions.
func (d *Daemon) sessionSearchPATH() string {
	return workerToolPATH(mergePATH(d.loginPATH(), os.Getenv("PATH")))
}

// workerToolDirs are the per-user program folders a login profile can miss.
var workerToolDirs = []string{
	filepath.Join(".local", "bin"),
}

// workerToolPATH is path with the per-user program folders that exist and that
// it lacks, after its own entries. A folder that is not there is left out.
func workerToolPATH(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return path
	}
	var dirs []string
	for _, rel := range workerToolDirs {
		dir := filepath.Join(home, rel)
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return mergePATH(path, strings.Join(dirs, string(os.PathListSeparator)))
}

// mergePATH is current with the entries of extra that it lacks, in order. The
// daemon's own entries stay first, so a tool that resolved before still does.
func mergePATH(current, extra string) string {
	seen := map[string]bool{}
	var out []string
	for _, list := range []string{current, extra} {
		for _, p := range filepath.SplitList(list) {
			if p == "" || !filepath.IsAbs(p) || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// systemCABundles are the places the OS keeps its trust store as one PEM file.
// It is a variable so a test can point it at a temporary file.
var systemCABundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",   // Debian, Ubuntu, Arch
	"/etc/pki/tls/certs/ca-bundle.crt",     // Fedora, RHEL
	"/etc/ssl/ca-bundle.pem",               // openSUSE
	"/etc/ssl/cert.pem",                    // Alpine, macOS
	"/usr/local/etc/openssl@3/cert.pem",    // Homebrew OpenSSL on an Intel Mac
	"/opt/homebrew/etc/openssl@3/cert.pem", // Homebrew OpenSSL on Apple silicon
}

// keychainBundle exports the macOS keychains as one PEM file. /etc/ssl/cert.pem
// holds only the roots Apple ships; a local CA that the owner trusted sits in
// a keychain, which is where uv's native TLS reads it. It is a variable so a
// test can replace the call.
var keychainBundle = func(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "security", "find-certificate", "-a", "-p",
		"/Library/Keychains/System.keychain", "/System/Library/Keychains/SystemRootCertificates.keychain").Output()
}

// systemCA is the path of the machine's trust store as one PEM file, or "".
func (d *Daemon) systemCA() string {
	d.workerEnvState.caOnce.Do(func() {
		if runtime.GOOS == "darwin" && d.cfg.StateDir != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if pem, err := keychainBundle(ctx); err == nil && bytes.Contains(pem, []byte("BEGIN CERTIFICATE")) {
				path := filepath.Join(d.cfg.StateDir, "system-ca-bundle.pem")
				if err := os.WriteFile(path, pem, 0o644); err == nil {
					d.workerEnvState.caBundle = path
					return
				}
			}
		}
		for _, p := range systemCABundles {
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
				d.workerEnvState.caBundle = p
				return
			}
		}
	})
	return d.workerEnvState.caBundle
}

// xcrunGit is the git that the /usr/bin/git shim of macOS runs, or "" when
// goos has no shim or xcrun cannot tell.
func xcrunGit(ctx context.Context, goos string) string {
	if goos != "darwin" {
		return ""
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/xcrun", "--find", "git").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// findXcrunGit is xcrunGit on this machine. It is a variable so a test can
// replace the call.
var findXcrunGit = func(ctx context.Context) string { return xcrunGit(ctx, runtime.GOOS) }

// macGitDir is the folder with the link to the real git, or "". The shim
// writes a lookup cache in the per-user system temp folder, which a worker's
// sandbox refuses, so git in a worker prints that error into its output. The
// folder holds only git: the developer folder also holds make, python3 and, in
// the Command Line Tools, a clang that finds no headers without its shim.
func (d *Daemon) macGitDir() string {
	d.workerEnvState.gitOnce.Do(func() {
		if d.cfg.StateDir == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		git := findXcrunGit(ctx)
		if !filepath.IsAbs(git) {
			return
		}
		dir := filepath.Join(d.cfg.StateDir, macGitName)
		link := filepath.Join(dir, "git")
		err := os.MkdirAll(dir, 0o755)
		if err == nil {
			if err = os.Remove(link); errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		}
		if err == nil {
			err = os.Symlink(git, link)
		}
		if err != nil {
			d.Logf("worker env: link to the real git: %v", err)
			return
		}
		d.workerEnvState.gitDir = dir
	})
	return d.workerEnvState.gitDir
}

// aheadOfUsrBin is path with dir just before /usr/bin, so every folder that
// already won over the system's programs still does. A path without /usr/bin
// stays as it is.
func aheadOfUsrBin(path, dir string) string {
	parts := slices.DeleteFunc(filepath.SplitList(path), func(p string) bool { return p == dir })
	i := slices.Index(parts, "/usr/bin")
	if dir == "" || i < 0 {
		return path
	}
	return strings.Join(slices.Insert(parts, i, dir), string(os.PathListSeparator))
}

// workerToolEnv is what every harness's worker process gets on top of the
// daemon's own environment. It names folders the way the OS does; what a tool
// wants by its own name is the owner's to set (workers.env). A variable the
// owner set in the daemon's environment for the TLS bundle is kept.
func (d *Daemon) workerToolEnv(w *worker) map[string]string {
	set := map[string]string{}
	for name, dir := range map[string]string{"XDG_CACHE_HOME": d.workerCacheHome(), "TMPDIR": d.workerTmpFor(w)} {
		// Made here: many tools do not make the folder a variable names.
		if err := os.MkdirAll(dir, 0o700); err != nil {
			d.Logf("worker %s: %s folder: %v", w.id, name, err)
			continue
		}
		set[name] = dir
	}
	if set["TMPDIR"] != "" {
		set["TMPPREFIX"] = filepath.Join(set["TMPDIR"], "zsh")
	}
	if set["XDG_CACHE_HOME"] != "" {
		set["SCCACHE_DIR"] = filepath.Join(set["XDG_CACHE_HOME"], "sccache")
	}
	set["PATH"] = aheadOfUsrBin(d.workerSearchPATH(), d.macGitDir())
	if w.harness == "agy" {
		// Antigravity runs its commands in a sandbox that cannot exec a Nix
		// program (agySandboxEnv). Its owner sessions and its workers get the
		// same PATH, so a worker's own shell tools find the programs they run.
		path, shell := agySandboxEnv(set["PATH"], os.Getenv("SHELL"))
		set["PATH"] = path
		if shell != "" {
			set["SHELL"] = shell
		}
	}
	if ca := d.systemCA(); ca != "" {
		// Some tools carry their own CA list, which lacks a local CA that the
		// system trusts. SSL_CERT_FILE is OpenSSL's name for the system's list.
		if os.Getenv("SSL_CERT_FILE") == "" {
			set["SSL_CERT_FILE"] = ca
		}
	}
	if base := d.workerPortBase(w); base > 0 {
		set["WORKER_PORT_BASE"] = fmt.Sprint(base)
	}
	d.addOwnerWorkerEnv(w, set)
	return set
}

// addOwnerWorkerEnv adds the variables of the workers.env setting, last, so the
// owner can change any of the daemon's own. $NAME in a value is the worker's
// variable of that name, else the daemon's.
func (d *Daemon) addOwnerWorkerEnv(w *worker, set map[string]string) {
	own := maps.Clone(set)
	lookup := func(name string) string {
		if v, ok := own[name]; ok {
			return v
		}
		return os.Getenv(name)
	}
	for _, entry := range d.SettingsSnapshot().Strings("workers.env", settings.Where{Repo: w.project}) {
		name, value, _ := strings.Cut(entry, "=")
		set[name] = os.Expand(value, lookup)
	}
}

// workerPortBase gives w a range of workerPortCount ports that no other live
// worker on this machine owns and that nothing listens on now. It keeps the
// range for the life of the worker. 0 means every range is taken.
func (d *Daemon) workerPortBase(w *worker) int {
	for {
		d.wmu.Lock()
		if w.portBase > 0 {
			defer d.wmu.Unlock()
			return w.portBase
		}
		used := map[int]bool{}
		for _, other := range d.workers {
			if other != w && other.portBase > 0 {
				used[other.portBase] = true
			}
		}
		d.wmu.Unlock()
		// The probe runs outside the lock; the claim below checks again.
		pick := 0
		for base := workerPortFirst; base+workerPortCount-1 <= workerPortLast; base += workerPortCount {
			if !used[base] && portRangeFree(base, workerPortCount) {
				pick = base
				break
			}
		}
		if pick == 0 {
			return 0
		}
		d.wmu.Lock()
		taken := false
		for _, other := range d.workers {
			if other != w && other.portBase == pick {
				taken = true
			}
		}
		if !taken && w.portBase == 0 {
			w.portBase = pick
		}
		d.wmu.Unlock()
	}
}

// portRangeFree tells whether nothing listens on the n ports from base.
func portRangeFree(base, n int) bool {
	for p := base; p < base+n; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			return false
		}
		ln.Close()
	}
	return true
}
