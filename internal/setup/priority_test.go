package setup

import (
	"os"
	"path/filepath"
	"runtime"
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

func TestRemovingTheDaemonServiceDropsTheSliceWeights(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd is Linux only")
	}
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
	if err := os.WriteFile(filepath.Join(systemdDir(), daemon.UnitName()), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (&runner{}).removeService(daemon); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(calls)
	if want := "--user revert " + lowprio.Slice; !strings.Contains(string(raw), want) {
		t.Errorf("systemctl calls lack %q:\n%s", want, raw)
	}
}
