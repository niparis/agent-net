package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/blcli"
)

// fakeQuotaWithAlibaba is what quota-axi 0.1.66 prints on the owner's machine:
// the alibaba provider carries the error bl_usage_malformed_json.
const fakeQuotaWithAlibaba = `{
  "generatedAt": "2026-12-20T21:32:56.000Z",
  "schemaVersion": 5,
  "providers": [
    {
      "provider": "claude",
      "plan": "max",
      "windows": [
        {"id": "seven_day", "label": "week", "kind": "weekly", "percentRemaining": 41,
         "resetsAt": "2026-12-27T09:00:00.000Z"}
      ],
      "state": {"status": "fresh", "stale": false}
    },
    {
      "provider": "alibaba",
      "windows": [],
      "state": {"status": "error", "stale": false, "error": "bl_usage_malformed_json"}
    }
  ]
}`

// fakeBlQuotaJSON is the shape `bl usage token-plan --output json` prints.
const fakeBlQuotaJSON = `{
  "per1MonthPercentage": 0.7417894916822888,
  "per1MonthResetTime": 1799683200000,
  "hasQuotaData": true
}`

const fakeBlResetAt = 1799683200

// setupBlTest makes dir the only place bl discovery can find a bl: the fake
// login shell and PATH both point there, and discovery stays in the test tree.
// The fake Node there lets the fake quota-axi run as it does in the other
// quota tests.
func setupBlTest(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\necho v22.19.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(t.TempDir(), "shell")
	body := "#!/bin/sh\nprintf '%s\\0' '" + dir + "' '' '' '' '' '' '' '' ''\n"
	if err := os.WriteFile(shell, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	t.Cleanup(blcli.SetDiscoveryRootForTesting(os.TempDir()))
}

// writeFakeBl writes an executable bl that prints body, then stderr, and exits
// with exitCode. It records its arguments in argsFile when one is given.
func writeFakeBl(t *testing.T, dir, body string, exitCode int, stderr, argsFile string) string {
	t.Helper()
	path := filepath.Join(dir, "bl")
	script := "#!/bin/sh\n"
	if argsFile != "" {
		script += "printf '%s\\n' \"$*\" >> " + argsFile + "\n"
	}
	if body != "" {
		script += "cat <<'BL_EOF'\n" + body + "\nBL_EOF\n"
	}
	if stderr != "" {
		script += "printf '%s\\n' '" + stderr + "' >&2\n"
	}
	script += "exit " + strconv.Itoa(exitCode) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBlTokenPlanReplacesTheAlibabaError(t *testing.T) {
	dir := t.TempDir()
	quotaPath := fakeQuotaAXI(t, dir, fakeQuotaWithAlibaba, filepath.Join(dir, "quota-args"))
	blDir := t.TempDir()
	writeFakeBl(t, blDir, fakeBlQuotaJSON, 0, "Update available: bl 2.26.0", filepath.Join(dir, "bl-args"))
	setupBlTest(t, blDir)

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), quotaPath)
	if q == nil {
		t.Fatal("refresh made no reading")
	}
	alibaba, ok := q.Provider("alibaba")
	if !ok || alibaba.Error != "" || alibaba.Stale {
		t.Fatalf("alibaba: %+v, present %v", alibaba, ok)
	}
	if len(alibaba.Windows) != 1 {
		t.Fatalf("alibaba windows: %+v", alibaba.Windows)
	}
	w := alibaba.Windows[0]
	if math.Abs(w.PercentUsed-74.17894916822888) > 1e-9 || w.ResetsAt != fakeBlResetAt ||
		w.Kind != "monthly" || w.Exhausted {
		t.Errorf("alibaba window: %+v", w)
	}
	if claude, ok := q.Provider("claude"); !ok || len(claude.Windows) != 1 || claude.Windows[0].PercentUsed != 59 {
		t.Errorf("claude was changed: %+v", claude)
	}
	if got := strings.TrimSpace(string(mustRead(t, filepath.Join(dir, "bl-args")))); got != "usage token-plan --output json" {
		t.Errorf("bl arguments: %q", got)
	}
}

func TestBlTokenPlanAddsAlibabaWhenQuotaAXIHasNone(t *testing.T) {
	dir := t.TempDir()
	quotaPath := fakeQuotaAXI(t, dir, `{"generatedAt":"2026-12-20T21:32:56.000Z","providers":[{"provider":"claude","windows":[],"state":{"status":"fresh"}}]}`, filepath.Join(dir, "quota-args"))
	blDir := t.TempDir()
	writeFakeBl(t, blDir, fakeBlQuotaJSON, 0, "", "")
	setupBlTest(t, blDir)

	q := testQuotaDaemon().refreshQuota(context.Background(), quotaPath)
	alibaba, ok := q.Provider("alibaba")
	if !ok || len(alibaba.Windows) != 1 || alibaba.Windows[0].ResetsAt != fakeBlResetAt {
		t.Fatalf("alibaba: %+v, present %v", alibaba, ok)
	}
}

func TestBlTokenPlanNotSignedInKeepsTheReading(t *testing.T) {
	dir := t.TempDir()
	quotaPath := fakeQuotaAXI(t, dir, fakeQuotaWithAlibaba, filepath.Join(dir, "quota-args"))
	blDir := t.TempDir()
	writeFakeBl(t, blDir, "", 3, "Console session is not logged in", "")
	setupBlTest(t, blDir)

	q := testQuotaDaemon().refreshQuota(context.Background(), quotaPath)
	alibaba, ok := q.Provider("alibaba")
	if !ok || alibaba.Error != "bl_usage_malformed_json" || len(alibaba.Windows) != 0 {
		t.Fatalf("alibaba: %+v, present %v", alibaba, ok)
	}
	if claude, ok := q.Provider("claude"); !ok || len(claude.Windows) != 1 {
		t.Errorf("the rest of the reading was lost: %+v", claude)
	}
}

func TestBlTokenPlanIgnoresStderr(t *testing.T) {
	dir := t.TempDir()
	quotaPath := fakeQuotaAXI(t, dir, fakeQuotaWithAlibaba, filepath.Join(dir, "quota-args"))
	blDir := t.TempDir()
	writeFakeBl(t, blDir, fakeBlQuotaJSON, 0, "warning: a newer bl is available", "")
	setupBlTest(t, blDir)

	q := testQuotaDaemon().refreshQuota(context.Background(), quotaPath)
	if alibaba, ok := q.Provider("alibaba"); !ok || len(alibaba.Windows) != 1 {
		t.Fatalf("stderr noise hid the reading: %+v", alibaba)
	}
}

func TestBlTokenPlanNoReadingKeepsTheReading(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		exit   int
		noBl   bool
		reason string
	}{
		{name: "no bl", noBl: true},
		{name: "bad json", body: "not json"},
		{name: "no quota data", body: `{"per1MonthPercentage": 0.5, "per1MonthResetTime": 1799683200000, "hasQuotaData": false}`},
		{name: "no percentage", body: `{"per1MonthResetTime": 1799683200000, "hasQuotaData": true}`},
		{name: "failed", body: fakeBlQuotaJSON, exit: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			quotaPath := fakeQuotaAXI(t, dir, fakeQuotaWithAlibaba, filepath.Join(dir, "quota-args"))
			blDir := t.TempDir()
			if !c.noBl {
				writeFakeBl(t, blDir, c.body, c.exit, "", "")
			}
			setupBlTest(t, blDir)

			q := testQuotaDaemon().refreshQuota(context.Background(), quotaPath)
			alibaba, ok := q.Provider("alibaba")
			if !ok || alibaba.Error != "bl_usage_malformed_json" || len(alibaba.Windows) != 0 {
				t.Fatalf("alibaba: %+v, present %v", alibaba, ok)
			}
			if claude, ok := q.Provider("claude"); !ok || len(claude.Windows) != 1 {
				t.Errorf("the rest of the reading was lost: %+v", claude)
			}
		})
	}
}

func TestBlSourceLogsOnlyWhenItChanges(t *testing.T) {
	dir := t.TempDir()
	quotaPath := fakeQuotaAXI(t, dir, fakeQuotaWithAlibaba, filepath.Join(dir, "quota-args"))
	blDir := t.TempDir()
	setupBlTest(t, blDir)
	var logged bytes.Buffer
	d := &Daemon{log: log.New(&logged, "", 0)}

	d.refreshQuota(context.Background(), quotaPath)
	if n := strings.Count(logged.String(), "bl: "); n != 1 {
		t.Fatalf("first run logged %d bl lines: %q", n, logged.String())
	}
	writeFakeBl(t, blDir, fakeBlQuotaJSON, 0, "", "")
	d.refreshQuota(context.Background(), quotaPath)
	if n := strings.Count(logged.String(), "bl: "); n != 2 {
		t.Fatalf("state change logged %d bl lines: %q", n, logged.String())
	}
	d.refreshQuota(context.Background(), quotaPath)
	if n := strings.Count(logged.String(), "bl: "); n != 2 {
		t.Fatalf("an unchanged state logged again: %q", logged.String())
	}
}

// TestBlTokenPlanRealRead prints the alibaba window agent-net builds from the
// real bl on this machine. The suite never reads the real logins: it only runs
// when the owner gives a home to read, and the bl call is read only.
func TestBlTokenPlanRealRead(t *testing.T) {
	realHome := os.Getenv("AGENT_NET_BL_PROOF_HOME")
	if realHome == "" {
		t.Skip("set AGENT_NET_BL_PROOF_HOME to a home where bl is signed in (read only)")
	}
	t.Cleanup(blcli.SetDiscoveryRootForTesting(""))
	t.Setenv("HOME", realHome)
	path, ok := blcli.Find()
	if !ok {
		t.Skip("no bl on this machine")
	}
	plan, err := blcli.ReadTokenPlan(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := blQuotaProvider(plan)
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("bl %s\n%s\nreset %s", path, raw, time.Unix(p.Windows[0].ResetsAt, 0).UTC())
	if p.Provider != "alibaba" || p.Error != "" || len(p.Windows) != 1 {
		t.Fatalf("alibaba: %+v", p)
	}
}
