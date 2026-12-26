package daemon

import (
	"context"
	"errors"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type deadOpenCodeClient struct {
	token, base, marker, worker string
	since                       time.Time
}

func openCodeServerArg(args []string) string {
	if len(args) < 2 || filepath.Base(args[0]) != "opencode" {
		return ""
	}
	for i, arg := range args[1:] {
		if arg == "--server" && i+2 < len(args) {
			return args[i+2]
		}
		if strings.HasPrefix(arg, "--server=") {
			return strings.TrimPrefix(arg, "--server=")
		}
	}
	return ""
}

func openCodeClientBase(args []string) string {
	value := openCodeServerArg(args)
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Port() == "" {
		return ""
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return ""
	}
	return strings.TrimRight(value, "/")
}

// openCodeSessionArg returns the --session value of an opencode command line.
func openCodeSessionArg(args []string) string {
	if len(args) < 2 || filepath.Base(args[0]) != "opencode" {
		return ""
	}
	for i, arg := range args[1:] {
		if arg == "--session" && i+2 < len(args) {
			return args[i+2]
		}
		if strings.HasPrefix(arg, "--session=") {
			return strings.TrimPrefix(arg, "--session=")
		}
	}
	return ""
}

// openCodeSessionViewer reports whether args launches an OpenCode TUI viewer
// attached to nativeID on the owner's loopback serviceURL.
func openCodeSessionViewer(args []string, serviceURL, nativeID string) bool {
	if serviceURL == "" || nativeID == "" {
		return false
	}
	return openCodeClientUsesService(args, serviceURL) && openCodeSessionArg(args) == nativeID
}

// An alias may refer to the same listener. A false positive merely defers a
// restart, so protect all loopback clients on the service's port.
func openCodeClientUsesService(args []string, base string) bool {
	client, err := url.Parse(openCodeServerArg(args))
	if err != nil || client.Scheme != "http" {
		return false
	}
	service, err := url.Parse(base)
	if err != nil || client.Port() == "" || client.Port() != service.Port() {
		return false
	}
	ip := net.ParseIP(client.Hostname())
	return client.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
}

// Only a refused loopback connection proves absence. Timeouts and permission
// errors leave the client alone.
func openCodePortDead(ctx context.Context, base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", u.Host)
	if err == nil {
		conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

func (c deadOpenCodeClient) matches(pid int, ops workerCleanupOps) bool {
	return ops.args != nil && openCodeClientBase(ops.args(pid)) == c.base && processEnvVar(pid, "AGENT_NET_SESSION") == c.marker && processEnvVar(pid, "AGENT_NET_WORKER") == c.worker
}

func (d *Daemon) deadOpenCodeCandidates(ctx context.Context, now time.Time, table map[int]procView, ops workerCleanupOps) map[int]deadOpenCodeClient {
	observed := map[int]deadOpenCodeClient{}
	if ops.args != nil {
		for pid, p := range table {
			if pid <= 1 || pid == ops.self || p.UID != ops.uid || p.EUID != ops.uid || p.Zombie || p.Token == "" || !strings.Contains(p.Command, "opencode") {
				continue
			}
			c := deadOpenCodeClient{token: p.Token, marker: processEnvVar(pid, "AGENT_NET_SESSION"), worker: processEnvVar(pid, "AGENT_NET_WORKER"), since: now}
			if c.marker == "" && c.worker == "" {
				continue
			}
			c.base = openCodeClientBase(ops.args(pid))
			if c.base != "" && openCodePortDead(ctx, c.base) {
				observed[pid] = c
			}
		}
	}
	d.deadOpenCodeMu.Lock()
	defer d.deadOpenCodeMu.Unlock()
	ready := map[int]deadOpenCodeClient{}
	for pid, c := range observed {
		if old, ok := d.deadOpenCode[pid]; ok && old.token == c.token && old.base == c.base && old.marker == c.marker && old.worker == c.worker {
			c.since = old.since
		}
		observed[pid] = c
		if now.Sub(c.since) > orphanGrace {
			ready[pid] = c
		}
	}
	d.deadOpenCode = observed
	return ready
}

func unmarkedOpenCodeClient(pid int, ops workerCleanupOps) bool {
	return ops.args != nil && openCodeServerArg(ops.args(pid)) != "" && processEnvVar(pid, "AGENT_NET_SESSION") == "" && processEnvVar(pid, "AGENT_NET_WORKER") == ""
}
