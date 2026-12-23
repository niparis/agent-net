package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/lowprio"
)

func TestGatewayServiceFilesAskForPriority(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gateway := Service{Name: "gateway", Args: []string{"gateway"}}
	daemon := Service{Name: "daemon", Args: []string{"daemon"}}

	unit := SystemdUnit(gateway, "/x/agent-net")
	for _, want := range []string{
		"\nCPUWeight=10000\n",
		"\nIOWeight=10000\n",
		// bfq reads the per-process class and priority even where the user's
		// systemd does not delegate the io controller.
		"\nIOSchedulingClass=best-effort\n",
		"\nIOSchedulingPriority=0\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("gateway unit lacks %q:\n%s", want, unit)
		}
	}
	if d := SystemdUnit(daemon, "/x/agent-net"); strings.Contains(d, "Weight=") || strings.Contains(d, "IOScheduling") {
		t.Errorf("only the gateway takes a weight or a scheduling class:\n%s", d)
	}
	const interactive = "<key>ProcessType</key>\n  <string>Interactive</string>"
	if plist := LaunchdPlist(gateway, "/x/agent-net", "/Users/me"); !strings.Contains(plist, interactive) {
		t.Errorf("gateway plist lacks ProcessType Interactive:\n%s", plist)
	}
	if plist := LaunchdPlist(daemon, "/x/agent-net", "/Users/me"); !strings.Contains(plist, interactive) {
		t.Errorf("daemon plist lacks ProcessType Interactive:\n%s", plist)
	}
}

// A machine set up by an older version gets the settings at the next daemon
// start, and a value the owner chose stays.
func TestRefreshGivesAnOldGatewayServicePriority(t *testing.T) {
	old := map[string]string{
		"linux":  "[Service]\nCPUWeight=500\nExecStart=/x/agent-net gateway\nRestart=on-failure\n",
		"darwin": "<plist version=\"1.0\">\n<dict>\n  <key>Label</key>\n  <string>com.agent-net.gateway</string>\n</dict>\n</plist>\n",
	}
	want := map[string][]string{
		"linux":  {"CPUWeight=500\n", "IOWeight=10000\n", "IOSchedulingClass=best-effort\n", "IOSchedulingPriority=0\n", "Nice=-10\n"},
		"darwin": {"<key>ProcessType</key>\n  <string>Interactive</string>\n</dict>\n</plist>"},
	}
	for platform, text := range old {
		dir := t.TempDir()
		// The fake systemctl takes the reload.
		if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		path := filepath.Join(dir, "gateway.service")
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := refreshGatewayPriority(platform, path, gatewayNice); err != nil {
			t.Fatal(err)
		}
		first, _ := os.ReadFile(path)
		for _, w := range want[platform] {
			if !strings.Contains(string(first), w) {
				t.Errorf("%s: missing %q:\n%s", platform, w, first)
			}
		}
		if strings.Contains(string(first), "CPUWeight=10000") {
			t.Errorf("%s: replaced the owner's weight:\n%s", platform, first)
		}
		if err := refreshGatewayPriority(platform, path, gatewayNice); err != nil {
			t.Fatal(err)
		}
		if again, _ := os.ReadFile(path); string(again) != string(first) {
			t.Errorf("%s: a second refresh changed the file:\n%s", platform, again)
		}
	}
}

func TestGatewayNiceIsWrittenOnlyWhereSystemdTakesIt(t *testing.T) {
	for exit, want := range map[string]int{"0": gatewayNice, "1": 0} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte("#!/bin/sh\nexit "+exit+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		if got := usableGatewayNice(); got != want {
			t.Errorf("systemd-run exit %s: Nice=%d, want %d", exit, got, want)
		}
	}
}

func TestRemovingTheDaemonServiceDropsTheSliceUnitAndItsWeights(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	calls := filepath.Join(home, "calls")
	if err := os.WriteFile(filepath.Join(home, "systemctl"), []byte("#!/bin/sh\necho \"$@\" >> '"+calls+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	daemon := Service{Name: "daemon"}
	if err := os.MkdirAll(systemdDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	slice := filepath.Join(systemdDir(), lowprio.Slice)
	for _, path := range []string{filepath.Join(systemdDir(), daemon.UnitName()), slice} {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := removeSystemd(daemon); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(calls)
	if want := "--user revert " + lowprio.Slice; !strings.Contains(string(raw), want) {
		t.Errorf("systemctl calls lack %q:\n%s", want, raw)
	}
	if exists(slice) {
		t.Error("uninstall left the slice unit")
	}
}

func fakeMemory(t *testing.T, bytes uint64) {
	t.Helper()
	old := physicalMemory
	physicalMemory = func() (uint64, error) { return bytes, nil }
	t.Cleanup(func() { physicalMemory = old })
}

func TestInstallingTheDaemonWritesTheWorkersSlice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	calls := filepath.Join(home, "calls")
	if err := os.WriteFile(filepath.Join(home, "systemctl"), []byte("#!/bin/sh\necho \"$@\" >> '"+calls+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	fakeMemory(t, 16<<30)
	if _, err := (&runner{Exe: "/x/agent-net"}).installSystemd(Service{Name: "daemon", Args: []string{"daemon"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(systemdDir(), lowprio.Slice))
	if err != nil {
		t.Fatalf("no slice unit: %v", err)
	}
	for _, want := range []string{"MemoryHigh=8192M\n", "MemoryMax=9830M\n"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("slice unit lacks %q:\n%s", want, raw)
		}
	}
	// The gateway's setup does not touch it.
	if err := os.Remove(filepath.Join(systemdDir(), lowprio.Slice)); err != nil {
		t.Fatal(err)
	}
	if _, err := (&runner{Exe: "/x/agent-net"}).installSystemd(Service{Name: "gateway", Args: []string{"gateway"}}); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(systemdDir(), lowprio.Slice)) {
		t.Error("the gateway install wrote the workers slice")
	}
}

// A machine set up by an older version gets the slice at the next daemon start
// without a restart of the daemon, and a file the owner edited stays.
func TestRefreshGivesAnOldDaemonMachineTheWorkersSlice(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\necho \"$@\" >> '"+calls+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	fakeMemory(t, 16<<30)
	unit := filepath.Join(dir, "agent-net-daemon.service")
	if err := os.WriteFile(unit, []byte("[Service]\nKillMode=process\nExecStart=/x/agent-net daemon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := refreshDaemonService("linux", unit, nil); err != nil {
		t.Fatal(err)
	}
	slice := filepath.Join(dir, lowprio.Slice)
	if raw, _ := os.ReadFile(slice); !strings.Contains(string(raw), "MemoryMax=9830M") {
		t.Errorf("no slice written:\n%s", raw)
	}
	if raw, _ := os.ReadFile(calls); string(raw) != "--user daemon-reload\n" {
		t.Errorf("systemctl calls = %q, want a reload and no restart", raw)
	}
	if err := os.WriteFile(slice, []byte("[Slice]\nMemoryMax=1G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	if err := refreshDaemonService("linux", unit, nil); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(slice); !strings.Contains(string(raw), "MemoryMax=1G") {
		t.Errorf("the owner's slice was replaced:\n%s", raw)
	}
}
