package daemon

import (
	"context"
	"encoding/json"
	"log"
)

// Read through Codex so project layers and machine requirements use the same
// source as a fresh CLI session. Do not infer a policy when none is configured.
func applyCodexResumePolicy(ctx context.Context, rpc ownerCodexRPC, params map[string]any) error {
	if _, rolePolicy := params["sandbox"]; rolePolicy {
		return nil
	}
	raw, err := rpc.call(ctx, "config/read", map[string]any{"cwd": params["cwd"], "includeLayers": false})
	if err != nil {
		log.Printf("read current Codex resume policy: %v; resuming without overrides", err)
		return nil
	}
	var out struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	for source, target := range map[string]string{"sandbox_mode": "sandbox", "approval_policy": "approvalPolicy"} {
		if value := out.Config[source]; len(value) > 0 && string(value) != "null" {
			var v any
			if err := json.Unmarshal(value, &v); err != nil {
				return err
			}
			params[target] = v
		}
	}
	if params["sandbox"] == "workspace-write" {
		if value := out.Config["sandbox_workspace_write"]; len(value) > 0 && string(value) != "null" {
			config, _ := params["config"].(map[string]any)
			if config == nil {
				config = map[string]any{}
				params["config"] = config
			}
			var v any
			if err := json.Unmarshal(value, &v); err != nil {
				return err
			}
			config["sandbox_workspace_write"] = v
		}
	}
	return nil
}
