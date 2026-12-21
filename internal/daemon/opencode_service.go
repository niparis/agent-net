package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
)

type openCodeServiceState struct {
	identity, name, stale string
	busy                  bool
}

type openCodeServiceOps struct {
	inspect func(context.Context) (openCodeServiceState, error)
	restart func(context.Context) error
}

func (d *Daemon) refreshOpenCodeService(ctx context.Context) error {
	if d.openCodeServiceTestOps != nil {
		return d.maintainOpenCodeService(ctx, *d.openCodeServiceTestOps)
	}
	return d.maintainOpenCodeService(ctx, openCodeServiceOps{inspect: d.inspectOpenCodeService, restart: func(ctx context.Context) error {
		bin, err := d.harnessBinary("opencode")
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		// OpenCode owns service.json and its service manager. Let it perform the
		// replacement rather than signalling a PID inferred from a process title.
		cmd := exec.CommandContext(ctx, bin, "service", "restart")
		cmd.Env = workerEnv(os.Environ(), map[string]string{"HOME": d.openCodeServiceHome()})
		if err := cmd.Run(); err != nil {
			return errors.New("OpenCode service restart failed")
		}
		return nil
	}})
}

func (d *Daemon) maintainOpenCodeService(ctx context.Context, ops openCodeServiceOps) error {
	if !d.openCodeServiceChecking.CompareAndSwap(false, true) {
		return errors.New("OpenCode service refresh is in progress; retry the start")
	}
	defer d.openCodeServiceChecking.Store(false)
	s, err := ops.inspect(ctx)
	if err != nil {
		return err
	}
	if s.stale == "" {
		return nil
	}
	if s.identity == d.openCodeServiceRestarted {
		return fmt.Errorf("%s is still stale (%s) after its restart; retry after the service is ready", s.name, s.stale)
	}
	staleError := func() error {
		return fmt.Errorf("%s is stale (%s) and still in use; it will restart when idle", s.name, s.stale)
	}
	if s.busy {
		return staleError()
	}
	// Re-read clients, turns and process identity immediately before the service
	// command, since discovery and an owner attach may have changed them.
	current, err := ops.inspect(ctx)
	if err != nil {
		return err
	}
	if current.identity != s.identity {
		return errors.New("OpenCode service changed during refresh; retry the start")
	}
	if current.stale == "" {
		return nil
	}
	if current.busy {
		return staleError()
	}
	if err := ops.restart(ctx); err != nil {
		return err
	}
	d.openCodeServiceRestarted = s.identity
	d.Logf("opencode.service.restart service=%q reason=%q", s.name, s.stale)
	return nil
}

func (d *Daemon) openCodeServiceHome() string {
	if d.cfg.HomeDir != "" {
		return d.cfg.HomeDir
	}
	home, _ := os.UserHomeDir()
	return home
}

func (d *Daemon) inspectOpenCodeService(ctx context.Context) (openCodeServiceState, error) {
	var out openCodeServiceState
	service, err := d.ownerOpenCodeService()
	if err != nil {
		return out, nil
	}
	table, err := processTable()
	if err != nil {
		return out, nil
	}
	home := d.openCodeServiceHome()
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(home, ".local", "state")
	}
	var server procView
	var serverArgs []string
	for pid, p := range table {
		if p.UID != os.Getuid() || p.EUID != os.Getuid() || p.Zombie || p.Token == "" || !strings.Contains(p.Command, "opencode") {
			continue
		}
		args := processArgs(pid)
		if len(args) < 3 || filepath.Base(args[0]) != "opencode" || args[1] != "serve" || !slices.Contains(args, "--service") {
			continue
		}
		procState := processEnvVar(pid, "XDG_STATE_HOME")
		if procState == "" {
			procState = filepath.Join(processEnvVar(pid, "HOME"), ".local", "state")
		}
		if filepath.Clean(procState) != filepath.Clean(state) {
			continue
		}
		if server.PID != 0 {
			return out, nil
		}
		server, serverArgs = p, args
	}
	if server.PID == 0 || server.Started.IsZero() {
		return out, nil
	}
	out.identity = fmt.Sprintf("%s/%d/%s", service.identity, server.PID, server.Token)
	out.name = fmt.Sprintf("OpenCode service pid %d at %s", server.PID, service.URL)
	bin, err := d.harnessBinary("opencode")
	if err != nil {
		return out, nil
	}
	if filepath.IsAbs(serverArgs[0]) {
		running, rerr := filepath.EvalSymlinks(serverArgs[0])
		installed, ierr := filepath.EvalSymlinks(bin)
		if os.IsNotExist(rerr) {
			out.stale = "running executable is gone"
		} else if rerr == nil && ierr == nil && running != installed {
			out.stale = "installed binary differs"
		}
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		config = filepath.Join(home, ".config")
	}
	if plugin, err := os.Stat(filepath.Join(config, "opencode", "plugins", "agent-net.ts")); err == nil && plugin.ModTime().After(server.Started) {
		out.stale = "plugin changed after the service started"
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	routes, err := d.discoverOpenCodeRoutes(check, service.URL, service.Password, "", service.identity)
	if err != nil {
		out.busy = true
		return out, nil
	}
	api := openCodeWorkerAPI(check, service.URL, service.Password)
	infoPath, err := routes.Path(opencodeapi.Info, "")
	if err == nil {
		if info, status, err := api("GET", infoPath, nil); err == nil && status == 200 {
			running := parseOpenCodeInfoVersion(info)
			installed := d.openCodeVersion()
			if running != "" && installed != "" && installed != "unknown" && running != installed {
				out.stale = "installed binary version differs"
			}
		}
	}
	if out.stale == "" {
		return out, nil
	}
	d.mu.Lock()
	for _, ls := range d.sessions {
		if ls.info.Harness == "opencode" && ls.info.Status != "exited" {
			out.busy = true
		}
	}
	d.mu.Unlock()
	d.wmu.Lock()
	for _, w := range d.workers {
		if w.harness == "opencode" && w.pid > 0 {
			out.busy = true
		}
	}
	d.wmu.Unlock()
	for pid, p := range table {
		if p.UID == os.Getuid() && !p.Zombie && strings.Contains(p.Command, "opencode") && openCodeClientUsesService(processArgs(pid), service.URL) {
			out.busy = true
		}
	}
	activePath, err := routes.Path(opencodeapi.ActiveSession, "")
	var active struct {
		Data map[string]struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if err != nil || !openCodeGet(check, service.URL, service.Password, activePath, &active) || active.Data == nil {
		out.busy = true
	} else {
		for _, s := range active.Data {
			if s.Type == "running" {
				out.busy = true
			}
		}
	}
	return out, nil
}
