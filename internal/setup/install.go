package setup

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/lowprio"
)

func systemdDir() string { return filepath.Join(home(), ".config", "systemd", "user") }
func launchAgentsDir() string {
	return filepath.Join(home(), "Library", "LaunchAgents")
}

// installService writes the service file and (re)starts the service so a new
// binary is picked up. It never runs sudo.
func (r *runner) installService(s Service) (string, error) {
	if r.installServiceFn != nil {
		return r.installServiceFn(s)
	}
	switch runtime.GOOS {
	case "linux":
		return r.installSystemd(s)
	case "darwin":
		return r.installLaunchd(s)
	}
	return fmt.Sprintf("skipped (no service support on %s)", runtime.GOOS), nil
}

func (r *runner) installSystemd(s Service) (string, error) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return "skipped (systemctl not found)", nil
	}
	if s.Name == "gateway" {
		s.Nice = usableGatewayNice()
	}
	changed, existed, err := writeIfChanged(filepath.Join(systemdDir(), s.UnitName()), []byte(SystemdUnit(s, r.Exe)), 0o644)
	if err != nil {
		return "", err
	}
	if s.Name == "daemon" {
		// Before the reload, so the daemon starts with the slice in place.
		if _, err := writeWorkersSlice(systemdDir(), true); err != nil {
			return "", err
		}
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", s.UnitName()},
		{"restart", s.UnitName()},
	} {
		if out, err := runCmd("", "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return "", fmt.Errorf("systemctl --user %s: %s", args[0], firstLine(out, err))
		}
	}
	if s.Name == "daemon" {
		if out, _ := runCmd("", "loginctl", "show-user", currentUser(), "-p", "Linger"); strings.Contains(out, "Linger=no") {
			r.hint("hint: to keep the services running when you are logged out, run: sudo loginctl enable-linger %s", currentUser())
		}
	}
	return serviceResult(changed, existed), nil
}

func (r *runner) installLaunchd(s Service) (string, error) {
	plist := filepath.Join(launchAgentsDir(), s.PlistName())
	changed, existed, err := writeIfChanged(plist, []byte(LaunchdPlist(s, r.Exe, home())), 0o644)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(home(), "Library", "Logs"), 0o755); err != nil {
		return "", err
	}
	launchctl, err := exec.LookPath("launchctl")
	if err != nil {
		return "", err
	}
	logPath := filepath.Join(home(), "Library", "Logs", s.LogName())
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return "", err
	}
	defer logFile.Close()
	cmd := launchdReloadCommand(launchctl, fmt.Sprintf("gui/%d", os.Getuid()), plist, s.Label())
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("launchctl bootstrap failed; see %s: %w", logPath, err)
	}
	return serviceResult(changed, existed), nil
}

// usableGatewayNice asks the user's systemd to run a command with the
// gateway's Nice=. Some versions refuse to start a unit whose value the user
// may not set, so it is written only when this works.
func usableGatewayNice() int {
	// The daemon asks at its start, so a systemd that does not answer must not
	// hold it up.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "systemd-run", "--user", "--wait", "--collect", "--quiet", fmt.Sprintf("--property=Nice=%d", gatewayNice), "true").Run(); err != nil {
		return 0
	}
	return gatewayNice
}

// RefreshDaemonUnit repairs old service files at daemon startup. A changed
// environment also reloads the job, since restarting a loaded launchd job
// keeps the old environment. The reload runs outside the daemon's group.
func RefreshDaemonUnit() {
	if os.Getenv("AGENT_NET_NO_SERVICE") == "1" {
		return
	}
	platform := runtime.GOOS
	var path, gateway string
	nice := 0
	switch platform {
	case "darwin":
		path = filepath.Join(launchAgentsDir(), Service{Name: "daemon"}.PlistName())
		gateway = filepath.Join(launchAgentsDir(), Service{Name: "gateway"}.PlistName())
	case "linux":
		if os.Getenv("INVOCATION_ID") == "" {
			return
		}
		path = filepath.Join(systemdDir(), Service{Name: "daemon"}.UnitName())
		gateway = filepath.Join(systemdDir(), Service{Name: "gateway"}.UnitName())
		if exists(gateway) {
			nice = usableGatewayNice()
		}
	default:
		return
	}
	if err := refreshGatewayPriority(platform, gateway, nice); err != nil {
		log.Printf("refresh gateway service: %v", err)
	}
	if err := refreshDaemonService(platform, path, daemonEnvironment(home())); err != nil {
		log.Printf("refresh daemon service: %v", err)
	}
}

// removeService stops a service and deletes its file. It reports whether the
// file existed.
func (r *runner) removeService(s Service) (string, error) {
	switch runtime.GOOS {
	case "linux":
		return removeSystemd(s)
	case "darwin":
		path := filepath.Join(launchAgentsDir(), s.PlistName())
		if !exists(path) {
			return "skipped (not installed)", nil
		}
		runCmd("", "launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), s.Label()))
		if err := os.Remove(path); err != nil {
			return "", err
		}
		return "ok (removed)", nil
	}
	return "skipped (no service support)", nil
}

func removeSystemd(s Service) (string, error) {
	path := filepath.Join(systemdDir(), s.UnitName())
	if !exists(path) {
		return "skipped (not installed)", nil
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		runCmd("", "systemctl", "--user", "disable", "--now", s.UnitName())
	}
	if err := os.Remove(path); err != nil {
		return "", err
	}
	if s.Name == "daemon" {
		if err := os.Remove(filepath.Join(systemdDir(), lowprio.Slice)); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		// Older daemons set the weights of the workers' slice at run time.
		if s.Name == "daemon" {
			runCmd("", "systemctl", "--user", "revert", lowprio.Slice)
		}
		runCmd("", "systemctl", "--user", "daemon-reload")
	}
	return "ok (removed)", nil
}

// serviceResult describes a service step. Both platforms always restart the
// service, so the text says what happened to the file and that it restarted.
func serviceResult(changed, existed bool) string {
	switch {
	case !changed:
		return "ok (restarted)"
	case existed:
		return "updated (restarted)"
	}
	return "ok (installed, started)"
}
