package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRefreshDaemonServiceEnvironmentReload(t *testing.T) {
	for _, platform := range []string{"darwin", "linux"} {
		t.Run(platform, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			for _, name := range []string{"launchctl", "systemctl"} {
				script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + calls + "'\n"
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			path := filepath.Join(dir, "service")
			content := "[Service]\nKillMode=process\nExecStart=/fake/agent-net daemon\n"
			if platform == "darwin" {
				content = "<plist><dict><key>EnvironmentVariables</key><dict></dict></dict></plist>"
			}
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			if err := refreshDaemonService(platform, path, []string{"PATH=/login/bin"}); err != nil {
				t.Fatal(err)
			}
			want := "--user daemon-reload\n--user --no-block restart agent-net-daemon.service\n"
			if platform == "darwin" {
				want = fmt.Sprintf("bootout gui/%d/com.agent-net.daemon\nbootstrap gui/%d %s\n", os.Getuid(), os.Getuid(), path)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				b, _ := os.ReadFile(calls)
				if string(b) == want {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("calls = %q, want %q", b, want)
				}
				time.Sleep(10 * time.Millisecond)
			}
			// A plist already rewritten by an older daemon still needs reloading.
			if err := os.Remove(calls); err != nil {
				t.Fatal(err)
			}
			if err := refreshDaemonService(platform, path, []string{"PATH=/login/bin"}); err != nil {
				t.Fatal(err)
			}
			deadline = time.Now().Add(2 * time.Second)
			for {
				b, _ := os.ReadFile(calls)
				if strings.Contains(string(b), "bootstrap") || strings.Contains(string(b), "restart") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("stale environment was not reloaded: %s", b)
				}
				time.Sleep(10 * time.Millisecond)
			}
			// Once running with the stored PATH, another start does no reload.
			t.Setenv("PATH", "/login/bin")
			if err := os.Remove(calls); err != nil {
				t.Fatal(err)
			}
			if err := refreshDaemonService(platform, path, []string{"PATH=/login/bin"}); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(calls); err == nil {
				t.Fatalf("unnecessary reload: %s", b)
			}
		})
	}
}

func TestRefreshDaemonServiceAddsProcessTypeOnDarwin(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	launchctl := filepath.Join(dir, "launchctl")
	if err := os.WriteFile(launchctl, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+calls+"'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	path := filepath.Join(dir, "daemon.plist")
	old := "<plist version=\"1.0\"><dict><key>Label</key><string>com.agent-net.daemon</string><key>EnvironmentVariables</key><dict><key>PATH</key><string>" + dir + "</string></dict></dict></plist>"
	if err := os.WriteFile(path, []byte(old), 0644); err != nil {
		t.Fatal(err)
	}
	if err := refreshDaemonService("darwin", path, []string{"PATH=" + dir}); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(first), "<key>ProcessType</key>\n  <string>Interactive</string>") {
		t.Fatalf("daemon plist lacks ProcessType Interactive:\n%s", first)
	}
	wantCalls := fmt.Sprintf("bootout gui/%d/com.agent-net.daemon\nbootstrap gui/%d %s\n", os.Getuid(), os.Getuid(), path)
	deadline := time.Now().Add(2 * time.Second)
	for {
		got, _ := os.ReadFile(calls)
		if string(got) == wantCalls {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reload calls = %q, want %q", got, wantCalls)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A second refresh must avoid looking up launchctl, which proves it did not
	// schedule another reload.
	if err := os.Remove(launchctl); err != nil {
		t.Fatal(err)
	}
	if err := refreshDaemonService("darwin", path, []string{"PATH=" + dir}); err != nil {
		t.Fatalf("idempotent refresh tried to reload: %v", err)
	}
	if again, err := os.ReadFile(path); err != nil || string(again) != string(first) {
		t.Fatalf("second refresh changed plist: %q, err %v", again, err)
	}

	// An explicit owner choice is preserved and does not trigger a reload.
	ownerPath := filepath.Join(dir, "owner.plist")
	owner := strings.Replace(string(first), "Interactive", "Background", 1)
	if err := os.WriteFile(ownerPath, []byte(owner), 0644); err != nil {
		t.Fatal(err)
	}
	if err := refreshDaemonService("darwin", ownerPath, []string{"PATH=" + dir}); err != nil {
		t.Fatalf("owner ProcessType triggered a reload: %v", err)
	}
	gotOwner, err := os.ReadFile(ownerPath)
	if err != nil || !strings.Contains(string(gotOwner), "<string>Background</string>") {
		t.Fatalf("owner ProcessType changed: %q, err %v", gotOwner, err)
	}
}
