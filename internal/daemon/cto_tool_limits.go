package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
)

type ctoPermission struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// ctoPermissions are the CTO agent's OpenCode rules. The CTO has full power
// (decision 0157): OpenCode's own defaults decide the built-in tools, as for
// a coding session. The rule allows its own MCP server without a prompt.
//
// The two read rules answer a real stall. OpenCode 2.3.0 asks before a read of
// a secrets file (read *.env ask, by default), and nobody watches the CTO to
// answer. A read of a file outside the folder, shell commands, edits outside the
// folder and a repeated call did not prompt in the same check. The later rules
// win over the defaults, so they allow the read (decision 0171).
func ctoPermissions() []ctoPermission {
	return []ctoPermission{
		{"agent-net-cto_*", "*", "allow"},
		{"read", "*.env", "allow"},
		{"read", "*.env.*", "allow"},
	}
}

// checkOpenCodeCTOAgent waits until the private server lists the cto agent. The
// server answers its first request before it has loaded the folder's config, so
// the first listing can lack the agent. On OpenCode 2.3.0 with a fresh home it
// appeared 1 to 3 s after the server started. The caller's context bounds the
// wait; the start uses its startup deadline.
func (d *Daemon) checkOpenCodeCTOAgent(ctx context.Context, info []byte) error {
	d.cto.mu.Lock()
	base, password, version, identity := d.cto.base, d.cto.password, d.cto.version, d.cto.identity
	d.cto.mu.Unlock()
	err := d.checkOpenCodeCTOAgentAt(ctx, base, password, &version, identity, info)
	if version != "" {
		d.cto.mu.Lock()
		d.cto.version = version
		d.cto.mu.Unlock()
	}
	return err
}

func (d *Daemon) checkOpenCodeCTOAgentAt(ctx context.Context, base, password string, version *string, identity string, info []byte) error {
	var parsed struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(info, &parsed) != nil || parsed.Version == "" {
		parsed.Version = "(unknown)"
	}
	if parsed.Version != "(unknown)" && version != nil {
		*version = parsed.Version
	}
	if d.log != nil {
		d.log.Printf("CTO OpenCode version: %s", parsed.Version)
	}
	v := ""
	if version != nil {
		v = *version
	}
	var lastErr error
	answered := false
	for {
		listed, err := d.ctoAgentListedAt(ctx, base, password, v, identity)
		if err == nil && listed {
			return nil
		}
		// A listing that the deadline cut short says nothing about the agents,
		// so it does not hide an earlier answer that the cto agent is missing.
		if err == nil {
			answered, lastErr = true, nil
		} else if !answered || ctx.Err() == nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return lastErr
			}
			return errors.New("CTO OpenCode: the cto agent is missing")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ctoAgentListed reports whether one listing of the private server has an
// enabled cto agent.
func (d *Daemon) ctoAgentListed(ctx context.Context) (bool, error) {
	d.cto.mu.Lock()
	base, password, version, identity := d.cto.base, d.cto.password, d.cto.version, d.cto.identity
	d.cto.mu.Unlock()
	return d.ctoAgentListedAt(ctx, base, password, version, identity)
}

func (d *Daemon) ctoAgentListedAt(ctx context.Context, base, password, version, identity string) (bool, error) {
	raw, err := d.ctoOpAt(ctx, base, password, version, identity, opencodeapi.Agents, "", "", nil)
	if err != nil {
		return false, fmt.Errorf("CTO OpenCode: read agents: %w", err)
	}
	var response struct {
		Data []struct {
			Name    string `json:"name"`
			Disable bool   `json:"disable"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return false, errors.New("CTO OpenCode: cannot read its agents")
	}
	for _, agent := range response.Data {
		if agent.Name == "cto" && !agent.Disable {
			return true, nil
		}
	}
	return false, nil
}
