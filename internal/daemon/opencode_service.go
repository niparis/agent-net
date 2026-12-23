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
	// holds names what uses the service and so blocks a restart: "session
	// ses_x", "worker w_x", "client pid 7" or "running turn ses_x".
	holds []string
	// unread is true when the service could not answer the route or turn reads.
	// That alone never blocks a restart: only something we can see using the
	// service does. Otherwise an old server that answers nothing, or whose
	// executable is gone, would stay for good.
	unread bool
}

func (s openCodeServiceState) busy() bool { return len(s.holds) > 0 }

type openCodeServiceOps struct {
	inspect func(context.Context) (openCodeServiceState, error)
	restart func(context.Context) error
}

// openCodeRestartCooldown is how long a stale reason, once restarted for, does
// not restart the service again.
const openCodeRestartCooldown = time.Hour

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

type openCodeRefreshRun struct {
	done chan struct{}
	err  error
}

// openCodeRefreshWait bounds how long a caller waits for a refresh already in
// progress. A fresh check takes about a second; a restart of the idle shared
// service can take longer, and a worker's private server need not wait for it.
const openCodeRefreshWait = 5 * time.Second

func (d *Daemon) maintainOpenCodeService(ctx context.Context, ops openCodeServiceOps) (err error) {
	run, mine := d.beginOpenCodeRefresh()
	if !mine {
		return d.waitOpenCodeRefresh(ctx, run)
	}
	defer func() { d.finishOpenCodeRefresh(run, err) }()
	return d.maintainOpenCodeServiceOnce(ctx, ops)
}

func (d *Daemon) beginOpenCodeRefresh() (run *openCodeRefreshRun, mine bool) {
	d.openCodeRefreshMu.Lock()
	defer d.openCodeRefreshMu.Unlock()
	if run = d.openCodeRefresh; run != nil {
		return run, false
	}
	run = &openCodeRefreshRun{done: make(chan struct{})}
	d.openCodeRefresh = run
	return run, true
}

func (d *Daemon) finishOpenCodeRefresh(run *openCodeRefreshRun, err error) {
	d.openCodeRefreshMu.Lock()
	run.err = err
	if d.openCodeRefresh == run {
		d.openCodeRefresh = nil
	}
	d.openCodeRefreshMu.Unlock()
	close(run.done)
}

// waitOpenCodeRefresh gives a caller the result of the refresh already running.
// If it is still running after the bound, the caller goes on without it.
func (d *Daemon) waitOpenCodeRefresh(ctx context.Context, run *openCodeRefreshRun) error {
	if f := d.cfg.testOpenCodeRefreshWait; f != nil {
		f()
	}
	timer := time.NewTimer(openCodeRefreshWait)
	defer timer.Stop()
	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		d.Logf("opencode.service.refresh_wait_timeout waited=%s", openCodeRefreshWait)
		return nil
	}
}

func (d *Daemon) maintainOpenCodeServiceOnce(ctx context.Context, ops openCodeServiceOps) error {
	s, err := ops.inspect(ctx)
	if err != nil {
		return err
	}
	if s.stale == "" {
		d.withholdOpenCode(ctx, false, "")
		return nil
	}
	if s.identity == d.openCodeServiceRestarted {
		return fmt.Errorf("%s is still stale (%s) after its restart; retry after the service is ready", s.name, s.stale)
	}
	inUse := func(s openCodeServiceState) error {
		d.noteStaleOpenCodeService(s)
		d.withholdOpenCode(ctx, true, fmt.Sprintf("its service is stale (%s) and in use by %s", s.stale, strings.Join(s.holds, ", ")))
		return fmt.Errorf("%s is stale (%s) and still in use by %s; it will restart when idle", s.name, s.stale, strings.Join(s.holds, ", "))
	}
	if s.busy() {
		return inUse(s)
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
		d.withholdOpenCode(ctx, false, "")
		return nil
	}
	if current.busy() {
		return inUse(current)
	}
	// A restart that does not clear the reason would repeat for as long as the
	// reason stays, and each restart gives the service a new pid, so the pid
	// cannot be the guard. Restart for one reason once an hour at most.
	if last, ok := d.openCodeServiceRestartedAt[current.stale]; ok && time.Since(last) < openCodeRestartCooldown {
		d.noteOpenCodeServiceLog(s.identity+"\x00"+current.stale+"\x00cooldown", "opencode.service.restart_skipped service=%q reason=%q last_restart=%s", s.name, current.stale, last.UTC().Format(time.RFC3339))
		d.withholdOpenCode(ctx, true, fmt.Sprintf("its service is stale (%s) again after a restart at %s", current.stale, last.UTC().Format("15:04 UTC")))
		return fmt.Errorf("%s is stale (%s) again, and it was restarted for that reason at %s; not restarting it again within %s", s.name, current.stale, last.UTC().Format("15:04 UTC"), openCodeRestartCooldown)
	}
	if err := ops.restart(ctx); err != nil {
		d.noteOpenCodeServiceLog(s.identity+"\x00restart failed", "opencode.service.restart_failed service=%q reason=%q error=%q", s.name, s.stale, err.Error())
		d.withholdOpenCode(ctx, true, fmt.Sprintf("its service is stale (%s) and would not restart", s.stale))
		return err
	}
	d.openCodeServiceRestarted = s.identity
	if d.openCodeServiceRestartedAt == nil {
		d.openCodeServiceRestartedAt = map[string]time.Time{}
	}
	d.openCodeServiceRestartedAt[current.stale] = time.Now()
	d.Logf("opencode.service.restart service=%q reason=%q read_error=%t", s.name, s.stale, current.unread)
	d.withholdOpenCode(ctx, false, "")
	return nil
}

// noteStaleOpenCodeService says once for each service and stale reason which
// check keeps a stale service running. It says it again when either changes.
func (d *Daemon) noteStaleOpenCodeService(s openCodeServiceState) {
	busy := strings.Join(s.holds, ", ")
	if s.unread {
		busy += ", read error"
	}
	d.noteOpenCodeServiceLog(s.identity+"\x00"+s.stale, "opencode.service.stale service=%q reason=%q busy=%q", s.name, s.stale, busy)
}

// noteOpenCodeServiceLog logs a line unless the last such line has the same key.
// The service is checked every few seconds, and one cause is one line.
func (d *Daemon) noteOpenCodeServiceLog(key, format string, args ...any) {
	if key == d.openCodeServiceLogged {
		return
	}
	d.openCodeServiceLogged = key
	d.Logf(format, args...)
}

// withholdOpenCode leaves opencode out of the harnesses this machine reports
// while its shared service is stale and cannot restart, so the picker sends
// OpenCode workers elsewhere and does not start them to see them bounce. It
// reports opencode again once the service is fresh.
func (d *Daemon) withholdOpenCode(ctx context.Context, withhold bool, why string) {
	d.hmu.Lock()
	if d.openCodeWithheld == withhold {
		d.hmu.Unlock()
		return
	}
	d.openCodeWithheld = withhold
	d.hgen++
	d.hmu.Unlock()
	if withhold {
		d.Logf("harnesses: opencode left out of the report: %s", why)
	} else {
		d.Logf("harnesses: opencode reported again")
	}
	d.publishHarnesses(ctx)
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
		out.unread = true
	} else if infoPath, err := routes.Path(opencodeapi.Info, ""); err == nil {
		api := openCodeWorkerAPI(check, service.URL, service.Password)
		if info, status, err := api("GET", infoPath, nil); err == nil && status == 200 {
			if openCodeVersionsDiffer(parseOpenCodeInfoVersion(info), d.openCodeVersion()) {
				out.stale = "installed binary version differs"
			}
		}
	}
	if out.stale == "" {
		return out, nil
	}
	holds := d.openCodeServiceUsers(table, service.URL)
	if err == nil {
		activePath, err := routes.Path(opencodeapi.ActiveSession, "")
		var active struct {
			Data map[string]struct {
				Type string `json:"type"`
			} `json:"data"`
		}
		if err != nil || !openCodeGet(check, service.URL, service.Password, activePath, &active) || active.Data == nil {
			out.unread = true
		} else {
			for id, s := range active.Data {
				if s.Type == "running" {
					holds = append(holds, "running turn "+id)
				}
			}
		}
	}
	slices.Sort(holds)
	out.holds = holds
	return out, nil
}

// openCodeServiceUsers names each OpenCode session, worker and terminal client
// of the daemon's own that uses the shared service.
func (d *Daemon) openCodeServiceUsers(table map[int]procView, serviceURL string) []string {
	var holds []string
	d.mu.Lock()
	for _, ls := range d.sessions {
		if ls.info.Harness == "opencode" && ls.info.Status != "exited" {
			holds = append(holds, "session "+ls.info.NativeID)
		}
	}
	d.mu.Unlock()
	d.wmu.Lock()
	for _, w := range d.workers {
		if w.harness == "opencode" && w.pid > 0 {
			holds = append(holds, "worker "+w.id)
		}
	}
	d.wmu.Unlock()
	for pid, p := range table {
		if p.UID == os.Getuid() && !p.Zombie && strings.Contains(p.Command, "opencode") && openCodeClientUsesService(processArgs(pid), serviceURL) {
			holds = append(holds, fmt.Sprintf("client pid %d", pid))
		}
	}
	return holds
}
