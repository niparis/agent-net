package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

type resumePolicyRPC struct{ config string }

func (r resumePolicyRPC) close() {}
func (r resumePolicyRPC) call(_ context.Context, method string, _ any) (json.RawMessage, error) {
	return json.RawMessage(r.config), nil
}

func TestCodexResumeCurrentPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, config              string
		wantSandbox, wantApproval any
	}{
		{"configured", `{"config":{"sandbox_mode":"danger-full-access","approval_policy":"never"}}`, "danger-full-access", "never"},
		{"unset", `{"config":{}}`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{"cwd": "/tmp"}
			if err := applyCodexResumePolicy(context.Background(), resumePolicyRPC{tc.config}, params); err != nil {
				t.Fatal(err)
			}
			if params["sandbox"] != tc.wantSandbox || params["approvalPolicy"] != tc.wantApproval {
				t.Fatalf("policy = %v", params)
			}
		})
	}
}

func TestCodexResumePreservesRolePolicy(t *testing.T) {
	params := map[string]any{"sandbox": "workspace-write", "approvalPolicy": "never"}
	if err := applyCodexResumePolicy(context.Background(), resumePolicyRPC{"invalid"}, params); err != nil {
		t.Fatal(err)
	}
	if params["sandbox"] != "workspace-write" || params["approvalPolicy"] != "never" {
		t.Fatal(params)
	}
}

func TestCodexResumeWorkspaceSettings(t *testing.T) {
	params := map[string]any{"cwd": "/tmp"}
	rpc := resumePolicyRPC{`{"config":{"sandbox_mode":"workspace-write","sandbox_workspace_write":{"network_access":false,"writable_roots":["/tmp/sample"]}}}`}
	if err := applyCodexResumePolicy(context.Background(), rpc, params); err != nil {
		t.Fatal(err)
	}
	config := params["config"].(map[string]any)
	workspace := config["sandbox_workspace_write"].(map[string]any)
	if workspace["network_access"] != false || workspace["writable_roots"].([]any)[0] != "/tmp/sample" {
		t.Fatal(params)
	}
}

type unavailableResumePolicyRPC struct {
	*idleUnloadingCodex
	params any
}

func (r *unavailableResumePolicyRPC) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "config/read" {
		return nil, fmt.Errorf("method not found: config/read (-32601)")
	}
	r.params = params
	return r.idleUnloadingCodex.call(ctx, method, params)
}

func TestCodexResumeConfigReadUnavailable(t *testing.T) {
	d, background := backgroundCodexFixture(t)
	rpc := &unavailableResumePolicyRPC{idleUnloadingCodex: background}
	path := t.TempDir()
	_, err := d.prepareOwnerCodexOn(context.Background(), protocol.StartedSession{Harness: "codex", NativeID: "saved-thread", Path: path}, true, rpc)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"cwd": path, "threadId": "saved-thread"}
	if background.resumes != 1 || !reflect.DeepEqual(rpc.params, want) {
		t.Fatalf("resumes = %d, params = %#v; want one resume with %#v", background.resumes, rpc.params, want)
	}
}
