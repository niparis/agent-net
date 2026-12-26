package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/harnesses"
)

// agent-net holds no knowledge of any language or build tool: what a worker
// gets on top of the daemon's environment, and what it may write, is named by
// the OS and never by a tool.
func TestWorkerSetupNamesNoBuildTool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, sub := range []string{".cargo/bin", ".bun/bin", "go/bin"} {
		if err := os.MkdirAll(filepath.Join(home, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	modCache := filepath.Join(t.TempDir(), "gomodcache")
	writeExecutable(t, filepath.Join(bin, "go"), "#!/bin/sh\necho "+modCache+"\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")

	d := commitTestDaemon(t)
	d.cfg.HarnessSearch = &harnesses.Options{PATH: bin, LoginShellPATH: func(context.Context) string { return "" }}
	repo := newRepo(t, "shop")
	for _, harness := range []string{"claude", "codex", "opencode", "pi", "agy", "cursor"} {
		w := envWorker(t, d)
		w.harness, w.path = harness, repo
		env := d.workerToolEnv(w)
		for k, v := range osSandboxSetEnv(osSandboxInput{WorkerDir: t.TempDir()}) {
			env["wrapped "+k] = v
		}
		for k, v := range env {
			name := strings.TrimPrefix(k, "wrapped ")
			for _, prefix := range []string{"GO", "CARGO", "UV_", "PIP_", "npm_"} {
				if strings.HasPrefix(name, prefix) {
					t.Errorf("%s: worker variable %s=%s names a build tool", harness, k, v)
				}
			}
		}
		for _, p := range filepath.SplitList(env["PATH"]) {
			if pathWithin(home, p) {
				t.Errorf("%s: PATH has a tool's folder %s", harness, p)
			}
		}
		fence := d.workerFence(context.Background(), w)
		for _, p := range slices.Concat(fence.Write, fence.Narrow) {
			if p == modCache || strings.Contains(filepath.Base(p), "gocache") || strings.Contains(filepath.Base(p), "gotmp") {
				t.Errorf("%s: writable folder %s is a build tool's", harness, p)
			}
		}
	}
}
