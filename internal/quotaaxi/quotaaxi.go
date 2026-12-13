// Package quotaaxi finds quota-axi, the CLI that reads the owner's
// subscription quotas (decision 0025).
//
// One rule finds the copy: the configured path, else the first owner copy in
// discovery order (PATH, then ~/.local/bin, then on macOS the usual Node
// folders), else agent-net's private copy from an earlier release. agent-net
// never installs or upgrades quota-axi. An older copy still runs: the JSON
// fields agent-net reads have not changed.
package quotaaxi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/loginpath"
)

const (
	// Version is the quota-axi release agent-net's private copy holds.
	Version = "0.1.69"
	// MinNode is the oldest Node that quota-axi supports.
	MinNode = "22.19"
	// NeedNodeMessage is the one line shown when Node is missing.
	NeedNodeMessage = "quota-axi needs Node 22.19 or newer; install Node to read provider quotas."

	quotaCommand = "quota-axi"
)

// ErrNeedNode means Node 22.19 or newer was not found.
var ErrNeedNode = errors.New(NeedNodeMessage)

// platform and homeDir are replaced in tests.
var (
	platform = runtime.GOOS
	homeDir  = os.UserHomeDir
)

type cachedVersion struct {
	mtime   int64
	version string
	err     error
}

var versionCache = struct {
	sync.Mutex
	byPath map[string]cachedVersion
}{byPath: make(map[string]cachedVersion)}

func home() string {
	if h, err := homeDir(); err == nil && h != "" {
		return h
	}
	return "."
}

// DataDir is the agent-net folder for data the binary writes.
func DataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "agent-net")
	}
	return filepath.Join(home(), ".local", "share", "agent-net")
}

// Prefix is the private npm prefix of agent-net's quota-axi copy.
func Prefix() string { return filepath.Join(DataDir(), "quota-axi") }

// Binary is the private quota-axi the daemon runs.
func Binary() string { return filepath.Join(Prefix(), "node_modules", ".bin", quotaCommand) }

func usable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// inDiscoveryRoot is always true outside tests. In a test it keeps copies on
// the real machine out of discovery. t.TempDir() puts folders under GOTMPDIR
// when that is set, which is not os.TempDir(), so both are allowed.
func inDiscoveryRoot(p string) bool {
	if testDiscoveryRoot == "" {
		return true
	}
	roots := []string{testDiscoveryRoot}
	if g := os.Getenv("GOTMPDIR"); g != "" {
		roots = append(roots, filepath.Clean(g))
	}
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, r+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// testDiscoveryRoot confines discovery to a temporary test tree when set.
var testDiscoveryRoot string

// SetDiscoveryRootForTesting confines candidates to a temporary test tree.
func SetDiscoveryRootForTesting(root string) func() {
	old := testDiscoveryRoot
	testDiscoveryRoot = filepath.Clean(root)
	return func() { testDiscoveryRoot = old }
}

// Copy describes one discovered executable, including copies that cannot run.
type Copy struct {
	Path    string
	Version string
	Runs    bool
	Private bool
}

// Choice is the selected executable and the reason it was chosen.
type Choice struct {
	Path    string `json:"path"`
	Version string `json:"version"`
	Why     string `json:"why"`
	Private bool   `json:"private"`
}

// Decide selects the copy: the first owner copy in discovery order, else the
// private copy. It has no side effects.
func Decide(copies []Copy) Choice {
	var private Copy
	for _, c := range copies {
		if !c.Runs {
			continue
		}
		if !c.Private {
			return Choice{c.Path, c.Version, "owner copy", false}
		}
		if private.Path == "" {
			private = c
		}
	}
	if private.Path != "" {
		return Choice{private.Path, private.Version, "no usable owner copy", true}
	}
	return Choice{}
}

// RemoveChoice removes the selected-copy record an earlier version wrote during
// uninstall. The record is no longer read or written.
func RemoveChoice(dir string) error {
	err := os.Remove(filepath.Join(dir, "quota-axi-choice.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Discover lists owner and private copies in search order. It does not change
// any copy. A failed version command leaves Runs false.
func Discover(configured string) []Copy {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		p, err := filepath.Abs(p)
		if err != nil || seen[p] || !usable(p) || !inDiscoveryRoot(p) {
			return
		}
		seen[p] = true
		paths = append(paths, p)
	}
	if configured != "" {
		if filepath.IsAbs(configured) {
			add(configured)
		} else if p, err := exec.LookPath(configured); err == nil {
			add(p)
		}
	}
	path := loginpath.Path()
	for _, dir := range filepath.SplitList(path) {
		if dir != "" {
			add(filepath.Join(dir, quotaCommand))
		}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" {
			add(filepath.Join(dir, quotaCommand))
		}
	}
	for _, dir := range append(append([]string{filepath.Join(home(), ".local", "bin")}, nvmBins()...), systemNodeDirs...) {
		add(filepath.Join(dir, quotaCommand))
	}
	add(Binary())
	copies := make([]Copy, 0, len(paths))
	for _, p := range paths {
		version, err := installedVersion(p, false)
		copies = append(copies, Copy{Path: p, Version: version, Runs: err == nil, Private: p == Binary()})
	}
	return copies
}

// Find returns the copy agent-net runs by the one rule: the configured path,
// else the first owner copy in discovery order, else the private copy. It does
// not install or record anything.
func Find(configured string, logf ...func(format string, args ...any)) (Choice, bool) {
	choice := Decide(Discover(configured))
	return choice, choice.Path != ""
}

// Path is Find as the executable path alone.
func Path(configured string, logf ...func(format string, args ...any)) (string, bool) {
	choice, ok := Find(configured, logf...)
	return choice.Path, ok
}

// InstalledVersion runs the fast version command and caches its answer until
// the executable's modification time changes.
func InstalledVersion(path string) (string, error) { return installedVersion(path, true) }

func installedVersion(path string, cachedOK bool) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	mtime := info.ModTime().UnixNano()
	versionCache.Lock()
	if cached, ok := versionCache.byPath[path]; cachedOK && ok && cached.mtime == mtime {
		versionCache.Unlock()
		return cached.version, cached.err
	}
	versionCache.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env, err := NodeExecEnv(path)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = env
	out, runErr := cmd.Output()
	var version string
	var parseErr error
	if runErr != nil {
		parseErr = fmt.Errorf("run --version: %w", runErr)
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 127 {
			parseErr = ErrNeedNode
		}
	} else if version = versionToken(string(out)); version == "" {
		parseErr = errors.New("--version printed no version")
	}

	versionCache.Lock()
	if parseErr == nil {
		versionCache.byPath[path] = cachedVersion{mtime: mtime, version: version, err: parseErr}
	}
	versionCache.Unlock()
	return version, parseErr
}

// versionToken is the version number in a --version line: "0.1.69" from
// "0.1.69", "quota-axi 0.1.69" or "v0.1.69".
func versionToken(raw string) string {
	for _, field := range strings.Fields(raw) {
		field = strings.TrimPrefix(field, "v")
		if field != "" && field[0] >= '0' && field[0] <= '9' {
			return field
		}
	}
	return ""
}

// systemNodeDirs are the usual Node folders outside PATH (Homebrew, the
// official installer). Tests clear it so the host's Node does not count.
var systemNodeDirs = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// SetSystemNodeDirsForTesting confines discovery in integration tests. It must
// be called before starting concurrent work; the returned function restores it.
func SetSystemNodeDirsForTesting(dirs []string) func() {
	old := systemNodeDirs
	systemNodeDirs = append([]string(nil), dirs...)
	return func() { systemNodeDirs = old }
}

// NodeExecEnv finds a supported Node for quota-axi.
//
// The child gets the same search path the daemon uses to find the agent
// harnesses, so the programs quota-axi runs (for example agy in ~/.local/bin)
// are found. HOME and USER are filled in when the service environment lacks
// them, because quota-axi uses both in its cache key.
func NodeExecEnv(path string) ([]string, error) {
	env := quietUpdateNotifier(os.Environ())
	loginPath := loginpath.Path()
	dirs := append([]string{filepath.Dir(path)}, nvmBins()...)
	dirs = append(dirs, systemNodeDirs...)
	dirs = append(dirs, filepath.SplitList(loginPath)...)
	if node, err := exec.LookPath("node"); err == nil {
		dirs = append(dirs, filepath.Dir(node))
	}
	for _, dir := range dirs {
		node := filepath.Join(dir, "node")
		if usable(node) && nodeVersionOK(node) {
			return setEnv(fillUserEnv(env), "PATH", quotaAXIPath(path, dir, loginPath)), nil
		}
	}
	return nil, ErrNeedNode
}

// updateNotifierEnv is the standard variable that turns off a CLI's update
// notice. bl prints that notice as a second JSON document after its usage
// output, and quota-axi cannot decode two documents.
const updateNotifierEnv = "NO_UPDATE_NOTIFIER"

// quietUpdateNotifier sets NO_UPDATE_NOTIFIER=1 unless the owner set a value.
// An empty value counts as unset, because bl then prints the notice anyway.
func quietUpdateNotifier(env []string) []string {
	if envHas(env, updateNotifierEnv) {
		return env
	}
	return setEnv(env, updateNotifierEnv, "1")
}

// envHome is the owner's home folder, from the process environment when it is
// there and from the user database otherwise.
func envHome() string {
	if h, err := homeDir(); err == nil && h != "" {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

// fillUserEnv sets HOME and USER when the service environment lacks them.
func fillUserEnv(env []string) []string {
	if !envHas(env, "HOME") {
		env = setEnv(env, "HOME", envHome())
	}
	if !envHas(env, "USER") {
		if u, err := user.Current(); err == nil && u.Username != "" {
			env = setEnv(env, "USER", u.Username)
		}
	}
	return env
}

// envHas reports whether key has a non-empty value in env.
func envHas(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return len(kv) > len(prefix)
		}
	}
	return false
}

// setEnv replaces key in env, or appends it.
func setEnv(env []string, key, value string) []string {
	if value == "" {
		return env
	}
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// quotaAXIPath is the PATH quota-axi runs with: its own folder and its Node
// folder first, then the folder list the daemon searches for the agent
// harnesses, then the login shell's PATH.
func quotaAXIPath(quotaPath, nodeDir, loginPath string) string {
	dirs := []string{filepath.Dir(quotaPath), nodeDir}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, harnesses.DefaultDirs(envHome())...)
	dirs = append(dirs, filepath.SplitList(loginPath)...)
	seen := map[string]bool{}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir == "" || dir == "." || seen[dir] {
			continue
		}
		seen[dir] = true
		out = append(out, dir)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// ServiceEnvironment returns the non-secret path settings that the daemon's
// service needs to find the same local quota stores as the setup shell. System
// services do not inherit variables exported by a shell profile. Provider
// credential variables are deliberately excluded.
func ServiceEnvironment(home string, source ...[]string) []string {
	environment := os.Environ()
	if len(source) > 0 {
		environment = source[0]
	}
	values := map[string]string{}
	xdgPathKeys := map[string]bool{
		"XDG_CACHE_HOME":  true,
		"XDG_CONFIG_HOME": true,
		"XDG_DATA_HOME":   true,
		"XDG_RUNTIME_DIR": true,
		"XDG_STATE_HOME":  true,
	}
	for _, item := range environment {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if xdgPathKeys[key] || key == "OPENCODE_DB" || key == "PI_CODING_AGENT_DIR" || key == "QUOTA_AXI_OPENCODE_GO_PI_AUTH" {
			if value != "" {
				values[key] = value
			}
		}
	}
	if home != "" {
		values["HOME"] = home
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

// nvmBins lists ~/.nvm/versions/node/<version>/bin from newest to oldest.
func nvmBins() []string {
	matches, _ := filepath.Glob(filepath.Join(home(), ".nvm", "versions", "node", "*", "bin"))
	sort.Slice(matches, func(i, j int) bool {
		return versionOf(matches[i]) > versionOf(matches[j])
	})
	return matches
}

// versionOf turns a .../node/v22.19.0/bin path into a number for sorting.
func versionOf(dir string) int {
	name := strings.TrimPrefix(filepath.Base(filepath.Dir(dir)), "v")
	parts := strings.Split(name, ".")
	n := 0
	for i, part := range parts {
		if i >= 3 {
			break
		}
		v, err := strconv.Atoi(part)
		if err != nil {
			break
		}
		n += v << (20 - 8*i)
	}
	return n
}

func nodeVersionOK(node string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, "--version").Output()
	if err != nil {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(string(out)), "v"), ".")
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major > 22 || (major == 22 && minor >= 19))
}

// Remove deletes the private copy left by an earlier release. removed is true
// when a folder was there.
func Remove() (removed bool, err error) {
	if !exists(Prefix()) {
		return false, nil
	}
	if err := os.RemoveAll(Prefix()); err != nil {
		return false, err
	}
	return true, nil
}
