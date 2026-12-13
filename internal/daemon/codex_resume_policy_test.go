package daemon

import (
	"context"
	"encoding/json"
	"testing"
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
