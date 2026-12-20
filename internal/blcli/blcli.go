// Package blcli finds the bl CLI and reads the Alibaba token-plan quota from
// it. agent-net reads bl directly because quota-axi cannot parse bl's usage
// output (it reports bl_usage_malformed_json). agent-net never signs bl in or
// out, never changes its config and never asks for account identity: the only
// command it runs is `bl usage token-plan --output json`.
package blcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/loginpath"
)

// Command is the executable agent-net looks for.
const Command = "bl"

// usageArgs are the only arguments agent-net passes. None of them signs bl in,
// signs it out or changes its config.
var usageArgs = []string{"usage", "token-plan", "--output", "json"}

// ErrNotSignedIn means bl answered with exit code 3, its expired-login code.
var ErrNotSignedIn = errors.New("bl is not signed in")

// TokenPlan is the JSON document bl prints for the token plan.
type TokenPlan struct {
	// Per1MonthPercentage is the share of the monthly window used, 0 to 1.
	Per1MonthPercentage *float64 `json:"per1MonthPercentage"`
	// Per1MonthResetTime is when the window resets, in Unix milliseconds.
	Per1MonthResetTime *int64 `json:"per1MonthResetTime"`
	HasQuotaData       bool   `json:"hasQuotaData"`
}

// testDiscoveryRoot confines discovery to a temporary test tree when set.
var testDiscoveryRoot string

// SetDiscoveryRootForTesting confines Find to a temporary test tree, so a test
// never picks up the real bl. An empty root lifts the confinement. The
// returned function restores the old root.
func SetDiscoveryRootForTesting(root string) func() {
	old := testDiscoveryRoot
	if strings.TrimSpace(root) == "" {
		testDiscoveryRoot = ""
	} else {
		testDiscoveryRoot = filepath.Clean(root)
	}
	return func() { testDiscoveryRoot = old }
}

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

func home() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "."
}

func usable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

// Find returns the bl to run: the first copy on the login shell PATH, the
// process PATH, then the user and Node folders agent-net already searches for
// the other CLIs. The daemon runs as a service whose PATH may be short, so the
// folders the owner's shell adds are searched too.
func Find() (string, bool) {
	for _, dir := range searchDirs() {
		path := filepath.Join(dir, Command)
		if usable(path) && inDiscoveryRoot(path) {
			return path, true
		}
	}
	return "", false
}

func searchDirs() []string {
	var dirs []string
	dirs = append(dirs, filepath.SplitList(loginpath.Path())...)
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, harnesses.DefaultDirs(home())...)
	return uniqueDirs(dirs)
}

func uniqueDirs(dirs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir == "" || dir == "." || seen[dir] {
			continue
		}
		seen[dir] = true
		out = append(out, dir)
	}
	return out
}

// ReadTokenPlan runs bl once and reads its one monthly window. bl prints
// update notices on stderr; only stdout is read. Exit code 3 means the login
// expired. A missing percentage or hasQuotaData false means bl has no reading.
func ReadTokenPlan(ctx context.Context, path string) (TokenPlan, error) {
	cmd := exec.CommandContext(ctx, path, usageArgs...)
	cmd.Env = childEnv(path)
	// A shell wrapper can leave a child holding stdout after the context kills
	// it. Stop waiting for the pipe after a short delay.
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 {
			return TokenPlan{}, ErrNotSignedIn
		}
		if ctx.Err() != nil {
			return TokenPlan{}, fmt.Errorf("bl did not answer in time")
		}
		return TokenPlan{}, fmt.Errorf("bl usage token-plan failed: %v", err)
	}
	var plan TokenPlan
	if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
		return TokenPlan{}, fmt.Errorf("bl printed bad JSON: %v", err)
	}
	if !plan.HasQuotaData {
		return TokenPlan{}, errors.New("bl reported no token-plan quota data")
	}
	if plan.Per1MonthPercentage == nil {
		return TokenPlan{}, errors.New("bl reported no token-plan percentage")
	}
	return plan, nil
}

// childEnv is the environment bl runs with. It gets a PATH that holds bl's own
// folder, the folders the daemon searches for the other CLIs and the login
// shell's PATH, so the Node that runs bl's script is found. HOME is filled in
// when the service environment lacks it, because bl keeps its login there.
func childEnv(path string) []string {
	env := os.Environ()
	dirs := append([]string{filepath.Dir(path)}, searchDirs()...)
	env = setEnv(env, "PATH", strings.Join(uniqueDirs(dirs), string(os.PathListSeparator)))
	if !envHas(env, "HOME") {
		env = setEnv(env, "HOME", home())
	}
	return env
}

func envHas(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return len(kv) > len(prefix)
		}
	}
	return false
}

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
