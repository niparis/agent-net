//go:build linux

package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseProcStatMajflt(t *testing.T) {
	// comm contains spaces and parentheses; field 12 (majflt) is 42.
	line := "1234 (agent (net) test) R 1 1234 1234 0 -1 4194304 999 0 42 5 0 0 0 0 20 0 1 0 123 456 789\n"
	got, ok := parseProcStatMajflt(line)
	if !ok || got != 42 {
		t.Fatalf("parseProcStatMajflt = (%d, %v), want (42, true)", got, ok)
	}
	if _, ok := parseProcStatMajflt("1234 (short) R 1 2"); ok {
		t.Fatal("expected parseProcStatMajflt to reject truncated line")
	}
}

func TestParseProcStatusSwap(t *testing.T) {
	status := "Name:\tagent-net\nVmRSS:\t   1024 kB\nVmSwap:\t   256 kB\n"
	got, ok := parseProcStatusSwap(status)
	if !ok || got != 256*1024 {
		t.Fatalf("parseProcStatusSwap = (%d, %v), want (%d, true)", got, ok, 256*1024)
	}
	if _, ok := parseProcStatusSwap("Name:\tagent-net\nVmRSS:\t1024 kB\n"); ok {
		t.Fatal("expected parseProcStatusSwap to return ok=false when VmSwap is missing")
	}
}

func TestParseProcIOReadBytes(t *testing.T) {
	raw := "rchar: 4092\nwchar: 0\nsyscr: 8\nsyscw: 0\nread_bytes: 16384\nwrite_bytes: 0\n"
	got, ok := parseProcIOReadBytes(raw)
	if !ok || got != 16384 {
		t.Fatalf("parseProcIOReadBytes = (%d, %v), want (16384, true)", got, ok)
	}
	if _, ok := parseProcIOReadBytes("rchar: 4092\nwrite_bytes: 0\n"); ok {
		t.Fatal("expected parseProcIOReadBytes to return ok=false when read_bytes is missing")
	}
}

func TestParsePSITotal(t *testing.T) {
	got := parsePSITotal("some avg10=1.00 avg60=0.50 avg300=0.10 total=123456\nfull avg10=0.80 avg60=0.40 avg300=0.05 total=78900\n")
	if !got.hasSome || got.someUsec != 123456 || !got.hasFull || got.fullUsec != 78900 {
		t.Fatalf("unexpected parsePSITotal: %+v", got)
	}
	someOnly := parsePSITotal("some avg10=0.00 avg60=0.00 avg300=0.00 total=5000\n")
	if !someOnly.hasSome || someOnly.someUsec != 5000 || someOnly.hasFull {
		t.Fatalf("unexpected some-only parsePSITotal: %+v", someOnly)
	}
}

func TestCgroupDirFromProc(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "cgroup")

	if err := os.WriteFile(proc, []byte("0::/user.slice/user-1000.slice/agent-net-gateway.service\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "user.slice", "user-1000.slice", "agent-net-gateway.service")
	if got := cgroupDirFromProc(proc, root); got != want {
		t.Fatalf("cgroupDirFromProc = %q, want %q", got, want)
	}

	if err := os.WriteFile(proc, []byte("0::/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cgroupDirFromProc(proc, root); got != root {
		t.Fatalf("cgroupDirFromProc(root) = %q, want %q", got, root)
	}

	if err := os.WriteFile(proc, []byte("0::relative/path\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cgroupDirFromProc(proc, root); got != "" {
		t.Fatalf("cgroupDirFromProc(relative) = %q, want empty", got)
	}
}

func TestFreezeSelfStatsDeltaAndFormat(t *testing.T) {
	root := t.TempDir()
	cg := filepath.Join(root, "user.slice", "gw.service")
	if err := os.MkdirAll(cg, 0o700); err != nil {
		t.Fatal(err)
	}
	statPath := filepath.Join(root, "stat")
	statusPath := filepath.Join(root, "status")
	ioPath := filepath.Join(root, "io")
	procCGPath := filepath.Join(root, "cgroup")
	if err := os.WriteFile(procCGPath, []byte("0::/user.slice/gw.service\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeSample := func(majflt, swapKiB, readBytes, ioSome, ioFull, memSome, memFull, cpuSome, cpuFull string) {
		t.Helper()
		_ = os.WriteFile(statPath, []byte("1 (agent-net) R 0 1 1 0 0 0 100 0 "+majflt+" 0 0 0\n"), 0o600)
		_ = os.WriteFile(statusPath, []byte("VmSwap:\t"+swapKiB+" kB\n"), 0o600)
		_ = os.WriteFile(ioPath, []byte("rchar: 1\nread_bytes: "+readBytes+"\nwrite_bytes: 0\n"), 0o600)
		_ = os.WriteFile(filepath.Join(cg, "io.pressure"), []byte("some avg10=0 total="+ioSome+"\nfull avg10=0 total="+ioFull+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(cg, "memory.pressure"), []byte("some avg10=0 total="+memSome+"\nfull avg10=0 total="+memFull+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(cg, "cpu.pressure"), []byte("some avg10=0 total="+cpuSome+"\nfull avg10=0 total="+cpuFull+"\n"), 0o600)
	}

	writeSample("100", "2048", "4096", "10000", "5000", "20000", "15000", "30000", "10000")
	prev := readFreezeSelfStatsFrom(statPath, statusPath, ioPath, procCGPath, root)

	writeSample("115", "1024", "12288", "18500", "12500", "24000", "18000", "31200", "10500")
	cur := readFreezeSelfStatsFrom(statPath, statusPath, ioPath, procCGPath, root)

	d := computeFreezeSelfDelta(prev, cur, 12*time.Second)
	line := formatLine(time.Unix(0, 0).UTC(), "freeze", d.kv()...)
	for _, want := range []string{
		"sample_ms=12000",
		"majflt=15",
		"swap_bytes=1048576",
		"swap_delta=-1048576",
		"read_bytes=8192",
		"cg_io_some_ms=8",
		"cg_io_full_ms=7",
		"cg_mem_some_ms=4",
		"cg_mem_full_ms=3",
		"cg_cpu_some_ms=1",
		"cg_cpu_full_ms=0",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("line missing %q:\n%s", want, line)
		}
	}

	// Counter going backwards clamps monotonic deltas to 0 instead of wrapping.
	clamped := computeFreezeSelfDelta(cur, prev, time.Second)
	if clamped.majfltDelta != 0 || clamped.readBytesDelta != 0 || clamped.io.someMS != 0 || clamped.io.fullMS != 0 {
		t.Fatalf("expected backwards monotonic counters clamped to 0, got %+v", clamped)
	}
	if clamped.swapDelta != 1024*1024 {
		t.Fatalf("expected signed swapDelta +%d, got %d", 1024*1024, clamped.swapDelta)
	}
}
