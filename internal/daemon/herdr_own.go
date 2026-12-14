package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// agent-net's own herdr server (decision 0154).
//
// A herdr session the owner runs himself is read-only for agent-net: the
// daemon lists its panes and reads their process info, and nothing else. It
// never creates a tab, runs a command, focuses, types into or closes a pane
// there. Everything agent-net hosts in herdr (a Pi session, a viewer asked
// from another machine, a sign-in asked from another machine) goes into the
// named herdr session "agent-net". A named session is a separate herdr server
// with its own socket, and `herdr --remote <host> --session agent-net`
// reaches it from another machine.

const agentNetHerdrSession = "agent-net"

// herdrRemoteArgv opens a herdr session on another machine through herdr's
// remote client, the path that carries the clipboard (decision 0046). Without
// a valid session name it opens that machine's default herdr session.
func herdrRemoteArgv(bin, target, session string) []string {
	argv := []string{bin, "--remote", target}
	if herdrSessionRe.MatchString(session) {
		argv = append(argv, "--session", session)
	}
	return argv
}

// herdrRemoteEnv is the environment of a herdr --remote client that agent-net
// runs. herdr keeps a client's log and sockets under
// <XDG_CONFIG_HOME>/herdr/sessions/<name>, the same folder as a local server of
// that name. A remote open named agent-net would therefore write into the local
// agent-net server's folder and could take its sockets with it. Point the
// client at agent-net's own state folder instead. It reads the owner's config
// through HERDR_CONFIG_PATH.
//
// herdr 0.9 draws the sidebar in the client, from the client's config, not the
// server's. So the client of agent-net's session reads agent-net's config,
// which hides the sidebar, whatever server runs there. An owner's session keeps
// the owner's config and sidebar.
func (d *Daemon) herdrRemoteEnv(bin, session string) map[string]string {
	env := map[string]string{"XDG_CONFIG_HOME": filepath.Join(StateDir(), "herdr-remote")}
	owner, err := herdrOwnConfigPath()
	if session == agentNetHerdrSession {
		if path, reason := agentNetHerdrConfigFor(bin, owner, err); reason == "" {
			env["HERDR_CONFIG_PATH"] = path
			return env
		} else if d.log != nil {
			d.Logf("agent-net's herdr window opens with its sidebar shown: %s", reason)
		}
	}
	if err == nil && fileExists(owner) {
		env["HERDR_CONFIG_PATH"] = owner
	}
	return env
}

// herdrCleanEnv is the daemon's environment without the variables that would
// point a herdr command at the herdr the daemon happens to run in.
func herdrCleanEnv() []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HERDR_SESSION=") && !strings.HasPrefix(kv, "HERDR_SOCKET_PATH=") {
			env = append(env, kv)
		}
	}
	return env
}

// agentNetHerdrSocket asks herdr where the agent-net session's socket is and
// whether its server runs. `session list` reads herdr's session folders; it
// sends nothing to a server.
func (d *Daemon) agentNetHerdrSocket(bin string) (socket string, running bool, err error) {
	out, err := d.herdrRun(bin, "", "session", "list", "--json")
	if err != nil {
		return "", false, err
	}
	var r struct {
		Sessions []struct {
			Name    string `json:"name"`
			Running bool   `json:"running"`
			Socket  string `json:"socket_path"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "", false, err
	}
	for _, s := range r.Sessions {
		if s.Name == agentNetHerdrSession && filepath.IsAbs(s.Socket) {
			d.herdrOwnMu.Lock()
			d.herdrOwnSocket = filepath.Clean(s.Socket)
			d.herdrOwnMu.Unlock()
			return filepath.Clean(s.Socket), s.Running, nil
		}
	}
	return "", false, nil
}

// agentNetHerdr returns the socket of agent-net's herdr server, and starts the
// server when it does not answer. A server left running by an older herdr is
// moved into this one (upgradeAgentNetHerdr). The server is in its own process
// session so that it, and what runs in it, outlives a daemon restart.
func (d *Daemon) agentNetHerdr(bin string) (string, error) {
	// refused is why a server that runs does not serve this herdr. It says more
	// than the exit of a second server, which cannot start beside it.
	var refused error
	ready := func() (string, bool) {
		socket, running, err := d.agentNetHerdrSocket(bin)
		if err != nil || !running || socket == "" {
			return "", false
		}
		_, err = d.herdrPanes(bin, socket)
		if err != nil {
			refused = err
		}
		return socket, err == nil
	}
	if socket, ok := ready(); ok {
		return socket, nil
	} else if herdrServerIsOlder(refused) {
		if err := d.upgradeAgentNetHerdr(bin, socket); err != nil {
			return "", err
		}
		return socket, nil
	}
	cmd := exec.Command(bin, "--session", agentNetHerdrSession, "server")
	cmd.Env = d.agentNetHerdrServerEnv(bin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var waitErr error
	done := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(done) }()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			if socket, ok := ready(); ok {
				return socket, nil
			}
			return "", firstNonNil(refused, fmt.Errorf("the agent-net herdr server exited: %v", firstNonNil(waitErr, errors.New("it did not answer"))))
		case <-deadline.C:
			return "", firstNonNil(refused, errors.New("the agent-net herdr server did not become ready within 3 seconds"))
		case <-ticker.C:
			if socket, ok := ready(); ok {
				return socket, nil
			}
		}
	}
}

// upgradeAgentNetHerdr moves agent-net's server, which an older herdr left
// running, into a server of bin with a live handoff, so nothing that runs in
// it ends. `herdr server stop` would end all of it. The handoff closes
// attached windows, so it waits until none is open.
func (d *Daemon) upgradeAgentNetHerdr(bin, socket string) error {
	supported, attached, err := herdrCanHandOff(socket)
	switch {
	case err != nil:
		return fmt.Errorf("its herdr server is old and %w", err)
	case !supported:
		return errors.New("its herdr server is old and cannot hand over its panes: restart it on that machine")
	case attached:
		return errors.New("close its herdr windows, then press Enter (its herdr server is old)")
	}
	if err := herdrHandOff(socket, bin, herdrConfigPathIn(d.agentNetHerdrServerEnv(bin))); err != nil {
		return fmt.Errorf("its herdr server is old and the handoff failed: %w", err)
	}
	// The old server answers until the new one takes over.
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err = d.herdrPanes(bin, socket); err == nil {
			d.herdrLogf("agent-net's herdr server moved its panes into %s: it ran an older herdr", bin)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its herdr server is old and the handoff did not finish: %w", err)
		}
	}
}

// isAgentNetHerdr says whether socket is agent-net's own herdr server. Any
// other herdr is the owner's and is read-only.
func (d *Daemon) isAgentNetHerdr(bin, socket string) bool {
	if !filepath.IsAbs(socket) {
		return false
	}
	d.herdrOwnMu.Lock()
	own := d.herdrOwnSocket
	d.herdrOwnMu.Unlock()
	if own == "" && bin != "" {
		own, _, _ = d.agentNetHerdrSocket(bin)
	}
	return own != "" && filepath.Clean(socket) == own
}

// herdrSessionOf names the herdr session a server belongs to, for
// `herdr --remote <host> --session <name>`. It is "" for the default session.
func (d *Daemon) herdrSessionOf(bin string, h herdrPane) string {
	if d.isAgentNetHerdr(bin, h.socket) {
		return agentNetHerdrSession
	}
	if h.session != "" {
		return h.session
	}
	// herdr keeps a named session's socket at <config>/herdr/sessions/<name>/herdr.sock.
	dir := filepath.Dir(h.socket)
	if filepath.IsAbs(h.socket) && filepath.Base(filepath.Dir(dir)) == "sessions" && herdrSessionRe.MatchString(filepath.Base(dir)) {
		return filepath.Base(dir)
	}
	return ""
}

// herdrSessionAttach is the command that attaches to a pane of a named herdr
// session on the machine that runs it. It names the session, not a socket,
// because it may run on another machine through ssh.
func (d *Daemon) herdrSessionAttach(session, pane string) []string {
	argv := []string{"env", "-u", "HERDR_SOCKET_PATH"}
	if session != "" {
		argv = append(argv, "HERDR_SESSION="+session)
	}
	if session == agentNetHerdrSession {
		argv = append(argv, d.agentNetClientConfigArg(d.herdrBinary(""))...)
	}
	return append(argv, "herdr", "agent", "attach", pane)
}
