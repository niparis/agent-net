package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/agentfiles"
	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

// An upgraded daemon removes the hook at start, without a setup run: the
// command the hook runs no longer exists.
func TestDaemonStartRemovesTheOldHintHook(t *testing.T) {
	testsock.Skip(t)
	// PATH alone does not keep the real claude out.
	t.Cleanup(agentfiles.SetClaudeFixedPathsForTesting(nil))
	home := t.TempDir()
	config := filepath.Join(home, "cfg")
	for k, v := range map[string]string{
		"HOME": home, "PATH": "/usr/bin:/bin", "SHELL": "/usr/bin/false",
		"XDG_CONFIG_HOME": "", "XDG_DATA_HOME": "", "XDG_STATE_HOME": "",
		"CLAUDE_CONFIG_DIR": "", "CODEX_HOME": "",
		"AGENT_NET_CONFIG_DIR":          config,
		"AGENT_NET_STATE_DIR":           filepath.Join(home, "state"),
		"AGENT_NET_SOCKET":              filepath.Join(testsock.Dir(t), "d.sock"),
		"AGENT_NET_CLAUDE_SESSIONS_DIR": filepath.Join(home, "sessions"),
		"AGENT_NET_GATEWAY_DATA":        filepath.Join(home, "gateway"),
		"AGENT_NET_NO_SERVICE":          "1",
		"AGENT_NET_NO_AUTO_UPGRADE":     "1",
	} {
		t.Setenv(k, v)
	}
	srv := httptest.NewTLSServer(nil)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	srv.Close() // the gateway is down: the removal must not need it
	fingerprint, err := protocol.CertFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	node, _ := json.Marshal(daemon.NodeConfig{GatewayURL: srv.URL, NodeID: "n_test", Token: "test", CASHA256: fingerprint})
	settings := filepath.Join(home, ".claude", "settings.json")
	for path, data := range map[string]string{
		filepath.Join(config, "node.json"): string(node),
		filepath.Join(config, "ca.pem"):    string(ca),
		settings:                           `{"model":"opus","hooks":{"PostToolUseFailure":[{"hooks":[{"type":"command","command":"/old/agent-net hint","timeout":2}]}],"Stop":[{"hooks":[{"type":"command","command":"notify-done"}]}]}}`,
	} {
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // start, then stop at once
	if err := cmdDaemon(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "agent-net hint") || !strings.Contains(string(got), "notify-done") || !strings.Contains(string(got), `"opus"`) {
		t.Errorf("settings after daemon start:\n%s", got)
	}
}
