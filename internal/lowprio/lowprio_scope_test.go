package lowprio

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSystemd puts fake systemctl and busctl first on PATH, makes process 1 the
// given init, and returns the file that lists their calls. Nothing here reaches
// the real user manager.
func fakeSystemd(t *testing.T, init string, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	for _, tool := range tools {
		script := "#!/bin/sh\necho " + tool + " \"$@\" >> '" + calls + "'\n"
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	UseFakeSystemd(t, init)
	return calls
}

func readCalls(t *testing.T, calls string) string {
	t.Helper()
	raw, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
}

func TestContainStartsAScopeOfTheWorkerInTheSlice(t *testing.T) {
	calls := fakeSystemd(t, "systemd", "systemctl", "busctl")
	if err := Contain("w_abc123", 4242); err != nil {
		t.Fatal(err)
	}
	got := readCalls(t, calls)
	for _, want := range []string{
		"StartTransientUnit ssa(sv)a(sa(sv)) agent-net-worker-w_abc123.scope fail 4",
		"PIDs au 1 4242",
		"Slice s " + Slice,
		"CollectMode s inactive-or-failed",
		// A stopped scope must not hold the end of a worker for the default 90 s.
		"TimeoutStopUSec t 10000000",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("calls lack %q:\n%s", want, got)
		}
	}
}

func TestContainLeavesSandboxProcessNumbersAlone(t *testing.T) {
	calls := fakeSystemd(t, "bwrap", "systemctl", "busctl")
	if err := Contain("w_abc123", 4242); !errors.Is(err, ErrNoUserSystemd) {
		t.Errorf("error = %v, want %v", err, ErrNoUserSystemd)
	}
	if got := readCalls(t, calls); got != "" {
		t.Errorf("systemd was given a process number of a sandbox:\n%s", got)
	}
}

func TestContainReportsATransientUnitSystemdRefuses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "busctl"), []byte("#!/bin/sh\necho 'Access denied' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	UseFakeSystemd(t, "systemd")
	err := Contain("w_abc123", 4242)
	if err == nil || !strings.Contains(err.Error(), "Access denied") {
		t.Errorf("error = %v, want systemd's own text", err)
	}
}

func TestStopScopeStopsTheScopeOfTheWorker(t *testing.T) {
	calls := fakeSystemd(t, "systemd", "systemctl", "busctl")
	StopScope("w_abc123")
	want := "systemctl --user stop --no-block agent-net-worker-w_abc123.scope"
	if got := readCalls(t, calls); !strings.Contains(got, want) {
		t.Errorf("calls lack %q:\n%s", want, got)
	}
}

func TestScopeNameKeepsOnlyCharactersAUnitNameTakes(t *testing.T) {
	if got, want := ScopeName("w_a.b/c d"), "agent-net-worker-w_a_b_c_d.scope"; got != want {
		t.Errorf("ScopeName = %q, want %q", got, want)
	}
}

func TestRaiseOOMScoreWritesTheWorkersScore(t *testing.T) {
	old := procRoot
	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = old })
	if err := os.MkdirAll(filepath.Join(procRoot, "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	raiseOOMScore(4242)
	raw, err := os.ReadFile(filepath.Join(procRoot, "4242", "oom_score_adj"))
	if err != nil || strings.TrimSpace(string(raw)) != "500" {
		t.Errorf("oom_score_adj = %q (%v), want 500", raw, err)
	}
}

func TestSliceUnitSetsTheMemoryLimitsFromThePhysicalMemory(t *testing.T) {
	const gib = 1 << 30
	unit := SliceUnit(16 * gib)
	for _, want := range []string{
		"# agent-net slice unit v1 sha256=",
		"[Slice]\n",
		"CPUWeight=1\n",
		"IOWeight=1\n",
		"MemoryMax=9830M\n", // 60% of 16384 MiB, rounded down
		"MemorySwapMax=0\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("slice unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "MemoryHigh=") {
		t.Errorf("slice unit sets MemoryHigh:\n%s", unit)
	}
}

func TestMemTotalReadsTheMeminfoFile(t *testing.T) {
	old := meminfoPath
	meminfoPath = filepath.Join(t.TempDir(), "meminfo")
	t.Cleanup(func() { meminfoPath = old })
	if err := os.WriteFile(meminfoPath, []byte("MemFree:  1 kB\nMemTotal:       16384000 kB\nMemAvailable: 5 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := MemTotal()
	if err != nil || got != 16384000*1024 {
		t.Errorf("MemTotal = %d (%v), want %d", got, err, 16384000*1024)
	}
}
