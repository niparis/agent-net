package setup

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// refreshDaemonService only operates on the daemon job. Tests supply a private
// service file and fake service commands. No service command runs if the file
// does not exist.
func refreshDaemonService(platform, path string, environment []string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	unitChanged := false
	processTypeChanged := false
	if platform == "linux" {
		var err error
		unitChanged, err = EnsureWorkersSurviveUnit(path)
		if err != nil {
			return err
		}
		sliceChanged, err := writeWorkersSlice(filepath.Dir(path), false)
		if err != nil {
			return err
		}
		unitChanged = unitChanged || sliceChanged
	}
	if platform == "darwin" {
		var err error
		processTypeChanged, err = ensureLaunchdInteractive(path)
		if err != nil {
			return err
		}
	}
	changed, err := EnsureDaemonServiceEnvironment(path, platform == "darwin", environment)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	stored := servicePATH(raw, platform == "darwin")
	stale := stored != "" && stored != os.Getenv("PATH")
	if platform == "linux" {
		if !unitChanged && !changed && !stale {
			return nil
		}
		if out, err := runCmd("", "systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl --user daemon-reload: %s", firstLine(out, err))
		}
		if changed || stale {
			if out, err := runCmd("", "systemctl", "--user", "--no-block", "restart", Service{Name: "daemon"}.UnitName()); err != nil {
				return fmt.Errorf("systemctl --user restart: %s", firstLine(out, err))
			}
		}
		return nil
	}
	if !processTypeChanged && !changed && !stale {
		return nil
	}
	launchctl, err := exec.LookPath("launchctl")
	if err != nil {
		return err
	}
	logPath := filepath.Join(home(), "Library", "Logs", "agent-net-daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("open LaunchAgent reload log: %w", err)
	}
	defer logFile.Close()
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	cmd := launchdReloadCommand(launchctl, domain, path, "com.agent-net.daemon")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start LaunchAgent reload: %w", err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("reload daemon LaunchAgent: %v", err)
		}
	}()
	return nil
}

// ensureLaunchdInteractive adds the launchd process type when the plist has
// none. An explicit ProcessType belongs to the owner and stays unchanged.
func ensureLaunchdInteractive(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, nil
	}
	text := string(raw)
	rootClose := strings.LastIndex(text, "</dict>")
	if strings.Contains(text, "<key>ProcessType</key>") || rootClose < 0 || strings.TrimSpace(text[rootClose+len("</dict>"):]) != "</plist>" {
		return false, nil
	}
	text = text[:rootClose] + launchdInteractive + text[rootClose:]
	return true, os.WriteFile(path, []byte(text), 0o644)
}

// refreshGatewayPriority adds the priority settings to a gateway service that
// an older setup wrote. A setting the file already has is the owner's choice
// and stays. systemd applies the new weights at the reload. launchd and Nice=
// take effect at the next start of the gateway, which is not forced here.
func refreshGatewayPriority(platform, path string, nice int) error {
	if platform == "darwin" {
		_, err := ensureLaunchdInteractive(path)
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil // no file: this machine runs no gateway service
	}
	text := string(raw)
	changed := false
	switch platform {
	case "linux":
		for _, line := range gatewayPriorityLines(nice) {
			key, _, _ := strings.Cut(line, "=")
			if strings.Contains(text, "\n"+key+"=") || !strings.Contains(text, "\nExecStart=") {
				continue
			}
			text = strings.Replace(text, "\nExecStart=", "\n"+line+"\nExecStart=", 1)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		return err
	}
	if platform == "linux" {
		if out, err := runCmd("", "systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl --user daemon-reload: %s", firstLine(out, err))
		}
	}
	return nil
}

// servicePATH reads the stored PATH rather than the current login settings:
// setup preserves explicit settings in existing service files.
func servicePATH(raw []byte, plist bool) string {
	if plist {
		decoder := xml.NewDecoder(bytes.NewReader(raw))
		for {
			token, err := decoder.Token()
			if err != nil {
				return ""
			}
			if start, ok := token.(xml.StartElement); ok && start.Name.Local == "key" {
				var key string
				if decoder.DecodeElement(&key, &start) != nil {
					return ""
				}
				if key == "PATH" {
					var value string
					if decoder.Decode(&value) == nil {
						return value
					}
					return ""
				}
			}
		}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "Environment=")
		if !ok {
			continue
		}
		if strings.HasPrefix(value, "\"") {
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
		}
		if path, ok := strings.CutPrefix(value, "PATH="); ok {
			return strings.ReplaceAll(path, "%%", "%")
		}
	}
	return ""
}

// The detached shell survives bootout of the daemon that started it.
const launchdReloadScript = `"$1" bootout "$2/$4"
attempt=1
while [ "$attempt" -le 60 ]; do
 printf 'reload LaunchAgent: bootstrap attempt %s\n' "$attempt"
 if "$1" bootstrap "$2" "$3"; then
  echo 'reload LaunchAgent: reload succeeded'
  exit 0
 fi
 attempt=$((attempt + 1))
 [ "$attempt" -le 60 ] && sleep 1
done
echo 'reload LaunchAgent: reload failed'
exit 1
`

func launchdReloadCommand(launchctl, domain, path, label string) *exec.Cmd {
	return exec.Command("/bin/sh", "-c", launchdReloadScript, "agent-net-reload", launchctl, domain, path, label)
}
