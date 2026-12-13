package usage

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestParseIOStat(t *testing.T) {
	sample := []byte(`      cpu    load average
 us sy id   1m   5m   15m
 28 15 57  160.50 158.47 138.82
 34 30 36  12.25  10.50   8.75
`)
	pct, split, load, ok := parseIOStat(sample)
	if !ok {
		t.Fatal("2-sample iostat output was rejected")
	}
	near(t, "busy pct", pct, 64, 1e-9)
	near(t, "user", split.User, 34, 1e-9)
	near(t, "sys", split.Sys, 30, 1e-9)
	near(t, "idle", split.Idle, 36, 1e-9)
	if load != [3]float64{12.25, 10.50, 8.75} {
		t.Errorf("load = %v, want [12.25 10.5 8.75]", load)
	}

	// Rounding and bounds: 100 - id handles rounded integer columns cleanly.
	cases := []struct {
		name string
		out  string
		want float64
	}{
		{
			name: "idle machine",
			out:  "      cpu    load average\n us sy id   1m   5m   15m\n 10 5 85 1.00 1.00 1.00\n  0  0 100  0.50  0.40  0.30\n",
			want: 0,
		},
		{
			name: "saturated machine",
			out:  "      cpu    load average\n us sy id   1m   5m   15m\n 10 5 85 1.00 1.00 1.00\n 70 30  0  8.00  7.50  6.00\n",
			want: 100,
		},
		{
			name: "rounded columns summing to 99",
			out:  "      cpu    load average\n us sy id   1m   5m   15m\n 10 5 85 1.00 1.00 1.00\n 33 33 33  4.00  3.50  3.00\n",
			want: 67,
		},
	}
	for _, tc := range cases {
		got, _, _, ok := parseIOStat([]byte(tc.out))
		if !ok {
			t.Errorf("%s: rejected", tc.name)
			continue
		}
		near(t, tc.name, got, tc.want, 1e-9)
	}

	// 1-sample output (boot average only) must be rejected.
	oneLine := []byte(`      cpu    load average
 us sy id   1m   5m   15m
 28 15 57  160.50 158.47 138.82
`)
	if _, _, _, ok := parseIOStat(oneLine); ok {
		t.Error("1-sample iostat output was accepted; boot average must never be used")
	}

	// Empty, header-only, wrong column count, or junk must be rejected.
	for _, bad := range []string{
		"",
		"      cpu    load average\n us sy id   1m   5m   15m\n",
		"garbage\nmore garbage\n",
		"1 2 3 4 5\n6 7 8 9 10\n",
		"1 2 3 4 5 6 7 8\n1 2 3 4 5 6 7 8\n",
	} {
		if _, _, _, ok := parseIOStat([]byte(bad)); ok {
			t.Errorf("bad iostat output %q was accepted", bad)
		}
	}
}

func TestPSReaderUsesIOStatAndFallsBack(t *testing.T) {
	t.Run("iostat succeeds", func(t *testing.T) {
		sysctlLoadCalls := 0
		r := &psReader{run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "ps":
				return []byte("  1  0  1000  0:01.00 /sbin/launchd\n"), nil
			case "iostat":
				wantArgs := []string{"-n", "0", "-C", "-c", "2", "-w", "1"}
				if len(args) != len(wantArgs) {
					t.Fatalf("iostat args = %v, want %v", args, wantArgs)
				}
				for i := range wantArgs {
					if args[i] != wantArgs[i] {
						t.Fatalf("iostat args = %v, want %v", args, wantArgs)
					}
				}
				return []byte("      cpu    load average\n us sy id   1m   5m   15m\n 10  5 85  1.00 1.00 1.00\n 42 26 32  4.50 3.25 2.00\n"), nil
			case "sysctl":
				switch args[1] {
				case "hw.ncpu":
					return []byte("8\n"), nil
				case "hw.memsize":
					return []byte("17179869184\n"), nil
				case "vm.loadavg":
					sysctlLoadCalls++
					return []byte("{ 9.00 9.00 9.00 }\n"), nil
				case "vm.swapusage":
					return []byte("total = 0.00M  used = 0.00M  free = 0.00M\n"), nil
				}
			case "vm_stat":
				return []byte("Mach Virtual Memory Statistics: (page size of 4096 bytes)\nAnonymous pages: 100.\nPages wired down: 50.\nPages occupied by compressor: 10.\nPages purgeable: 0.\n"), nil
			}
			t.Fatalf("unexpected command %s %v", name, args)
			return nil, nil
		}}
		snap, err := r.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !snap.M.HaveCPUPct {
			t.Fatal("HaveCPUPct is false, want true")
		}
		near(t, "CPUPct", snap.M.CPUPct, 68, 1e-9)
		if !snap.M.HaveSplit {
			t.Fatal("HaveSplit is false, want true")
		}
		near(t, "Split.User", snap.M.Split.User, 42, 1e-9)
		near(t, "Split.Sys", snap.M.Split.Sys, 26, 1e-9)
		near(t, "Split.Idle", snap.M.Split.Idle, 32, 1e-9)
		if snap.M.Load != [3]float64{4.50, 3.25, 2.00} {
			t.Errorf("Load = %v, want [4.5 3.25 2]", snap.M.Load)
		}
		if sysctlLoadCalls != 0 {
			t.Errorf("sysctl vm.loadavg called %d times when iostat succeeded", sysctlLoadCalls)
		}
	})

	t.Run("iostat fails and falls back to ps sum and sysctl loadavg", func(t *testing.T) {
		step := 0
		r := &psReader{run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "ps":
				step++
				if step == 1 {
					return []byte("  1  0  1000  0:00.00 /sbin/launchd\n 20  1  2000  0:00.00 /bin/zsh\n"), nil
				}
				return []byte("  1  0  1000  0:05.00 /sbin/launchd\n 20  1  2000  0:05.00 /bin/zsh\n"), nil
			case "iostat":
				return nil, errors.New("iostat unavailable")
			case "sysctl":
				switch args[1] {
				case "hw.ncpu":
					return []byte("4\n"), nil
				case "hw.memsize":
					return []byte("8589934592\n"), nil
				case "vm.loadavg":
					return []byte("{ 1.50 2.50 3.50 }\n"), nil
				case "vm.swapusage":
					return []byte("total = 0.00M  used = 0.00M  free = 0.00M\n"), nil
				}
			case "vm_stat":
				return []byte("Mach Virtual Memory Statistics: (page size of 4096 bytes)\nAnonymous pages: 100.\nPages wired down: 50.\nPages occupied by compressor: 10.\nPages purgeable: 0.\n"), nil
			}
			t.Fatalf("unexpected command %s %v", name, args)
			return nil, nil
		}}
		snap1, err := r.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap1.M.HaveCPUPct || snap1.M.HaveSplit {
			t.Fatalf("expected HaveCPUPct=false and HaveSplit=false on iostat error, got %+v", snap1.M)
		}
		if snap1.M.Load != [3]float64{1.5, 2.5, 3.5} {
			t.Errorf("fallback load = %v, want [1.5 2.5 3.5]", snap1.M.Load)
		}
		snap2, err := r.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// Give deterministic timestamps 5 s apart: 10 CPU seconds on 4 cores = 50%.
		snap1.At = t0
		snap2.At = t0.Add(5 * time.Second)
		s, _ := newFake(snap1, snap2)
		s.Sample(context.Background())
		s.Sample(context.Background())
		m, _ := s.Machine()
		near(t, "fallback ps cpu", m.CPU.Now, 50, 1e-9)
	})
}

func TestSamplerAveragesUsesIOStatCPUPct(t *testing.T) {
	// Simulate macOS snapshots where live ps processes show zero CPU growth
	// (short-lived build forks and kernel time), while iostat reports true
	// whole-machine CPU%: 20% for the first 20 samples, then 80% for 20.
	var snaps []Snapshot
	for i := 0; i < 40; i++ {
		pct := 20.0
		sys := 8.0
		if i >= 20 {
			pct = 80.0
			sys = 30.0
		}
		s := snapAt(i*10, 0, 0, [4]float64{1, 1, 1, 1}, [4]uint64{})
		s.M.CPUPct = pct
		s.M.HaveCPUPct = true
		s.M.Split = CPUSplit{User: pct - sys, Sys: sys, Idle: 100 - pct}
		s.M.HaveSplit = true
		snaps = append(snaps, s)
	}
	s, _ := newFake(snaps...)
	ctx := context.Background()

	// The first sample already has a real iostat interval.
	s.Sample(ctx)
	m, ok := s.Machine()
	if !ok {
		t.Fatal("no machine data after first sample")
	}
	if m.Samples != 1 {
		t.Fatalf("samples after first iostat reading = %d, want 1", m.Samples)
	}
	near(t, "first sample cpu", m.CPU.Now, 20, 1e-9)
	if !m.HaveSplit {
		t.Fatal("HaveSplit is false after first iostat reading")
	}
	near(t, "first split user", m.Split.User, 12, 1e-9)
	near(t, "first split sys", m.Split.Sys, 8, 1e-9)
	near(t, "first split idle", m.Split.Idle, 80, 1e-9)

	for i := 1; i < len(snaps); i++ {
		s.Sample(ctx)
	}
	a1 := s.Averages(time.Minute)
	a5 := s.Averages(5 * time.Minute)
	near(t, "cpu 1 min", a1.CPU, 80, 1e-9)
	// 31 samples in the 5-minute window: 11 at 20% and 20 at 80%.
	near(t, "cpu 5 min", a5.CPU, (11*20.0+20*80.0)/31, 1e-9)
	if a5.Samples != 31 {
		t.Errorf("5-min samples = %d, want 31", a5.Samples)
	}
}
