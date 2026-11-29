package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestWorkerSandboxLegacyBackupDoesNotOverrideSettings(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.AddArchitect("shop", "owner"); err != nil {
		t.Fatal(err)
	}
	legacyNodeSetting(t, s, "shop", "worker_sandbox", "read-only")
	if err := s.SetNodeSetting("shop", protocol.SettingWorkerSandbox, protocol.WorkersSandboxed, "owner"); err != nil {
		t.Fatal(err)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if n.Name == "shop" && n.Settings[protocol.SettingWorkerSandbox] != protocol.WorkersSandboxed {
			t.Fatalf("stale graph: %+v", n.Settings)
		}
	}
	if err := s.RemoveArchitect("shop", "owner"); err != nil {
		t.Fatal(err)
	}
}
