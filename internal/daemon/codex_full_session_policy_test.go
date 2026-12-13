package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

type fullSessionPolicyRPC struct {
	*idleUnloadingCodex
	params map[string]any
}

func (r *fullSessionPolicyRPC) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method != "thread/start" && method != "thread/resume" {
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	r.params = params.(map[string]any)
	return r.idleUnloadingCodex.call(ctx, "thread/resume", params)
}

func TestCodexFullSessionPolicy(t *testing.T) {
	for _, resume := range []bool{false, true} {
		for _, config := range []string{"", "sandbox_mode = \"read-only\"\napproval_policy = \"on-request\"\n"} {
			t.Run(fmt.Sprintf("resume=%t/configured=%t", resume, config != ""), func(t *testing.T) {
				d, background := backgroundCodexFixture(t)
				home := t.TempDir()
				t.Setenv("CODEX_HOME", home)
				d.cfg.CodexHome = home
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				rpc := &fullSessionPolicyRPC{idleUnloadingCodex: background}
				_, err := d.prepareOwnerCodexOn(context.Background(), protocol.StartedSession{Harness: "codex", NativeID: "saved-thread", Path: t.TempDir()}, resume, rpc)
				if err != nil {
					t.Fatal(err)
				}
				if rpc.params["sandbox"] != "danger-full-access" || rpc.params["approvalPolicy"] != "never" {
					t.Fatalf("full session policy = %v", rpc.params)
				}
			})
		}
	}
}
