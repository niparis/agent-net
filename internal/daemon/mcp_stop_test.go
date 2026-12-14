package daemon

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestStopWhileMCPReportIsBlocked(t *testing.T) {
	useHelper(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ != "mcp.report" {
				return nil, false, nil
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return nil, true, ctx.Err()
			case <-release:
				return nil, true, nil
			}
		}
	}})
	// The server is added through the gateway, not by a direct reconcile: the
	// node's first mcp.sync can still be on its way when startNode returns, and
	// its empty list would stop a server the gateway does not know.
	cliClient(t, n).mustCall("mcp_add", protocol.MCPAdd{Server: stdioSpec("shutdown")})
	// The report follows the helper's start, a test binary under the race
	// detector, its MCP handshake and its tool list. The daemon gives that up to
	// probeTimeout per step, so the wait is scaled like the other waits for a
	// server to come up.
	select {
	case <-entered:
	case <-time.After(scaled(20 * time.Second)):
		close(release)
		t.Fatal("MCP report did not start")
	}
	done := make(chan struct{})
	go func() { n.d.Stop(); close(done) }()
	select {
	case <-done:
		close(release)
	case <-time.After(500 * time.Millisecond):
		buf := make([]byte, 1<<20)
		count := runtime.Stack(buf, true)
		t.Logf("goroutines during stop:\n%s", buf[:count])
		close(release)
		<-done
		t.Fatal("daemon stop blocked on MCP report")
	}
}

func TestSlowStopLogsSlowestPart(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	if err := n.d.ctoDispatchMu.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { n.d.Stop(); close(done) }()
	eventually(t, "stop has begun", n.d.stopping)
	<-time.After(1100 * time.Millisecond)
	n.d.ctoDispatchMu.unlock()
	<-done
	if got := n.logs.String(); !strings.Contains(got, "daemon.stop took=") || !strings.Contains(got, "slowest=cto") {
		t.Fatalf("missing slow stop detail: %s", got)
	}
}

func TestFastStopDoesNotLogSlowStop(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	n.d.Stop()
	if got := n.logs.String(); strings.Contains(got, "daemon.stop took=") {
		t.Fatalf("unexpected slow stop log: %s", got)
	}
}
