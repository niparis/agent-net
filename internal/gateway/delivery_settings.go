package gateway

import (
	"context"
	"database/sql"
	"encoding/json"

	dbsettings "github.com/niparis/agent-net/internal/db/settings"
	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
)

var deliveryNodeKeys = map[string]string{
	protocol.SettingWorkerSandbox: "workers.sandbox_level",
	protocol.SettingAutonomy:      "charter.autonomy_mode",
	protocol.SettingWakeOnMessage: "charter.wake_on_message",
	protocol.SettingLoopEvery:     "loop.every",
	protocol.SettingLoopPrompt:    "loop.prompt",
	protocol.SettingLoopMode:      "loop.mode",
	protocol.SettingLoopPlan:      "loop.plan",
}

// nodeEffectiveSettings lives in internal/org. Gateway callers that still need
// it read org.NodeEffectiveSettings.

// nodeExplicitSettings returns the overrides a node has at its level. A repo and
// an agent can share a name, so the level keeps one from showing the other's.
func (s *Store) nodeExplicitSettings(node, level string) (map[string]string, error) {
	snap, err := s.SettingsSnapshot()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, v := range snap.Values {
		if v.Level != level || v.Scope != node || v.Item != "" {
			continue
		}
		for old, key := range deliveryNodeKeys {
			if key == v.Key {
				var x string
				if json.Unmarshal(v.Value, &x) == nil && protocol.ValidateNodeSetting(old, x) == nil {
					out[old] = x
				}
			}
		}
	}
	return out, nil
}

// removeRepoSettingsTx removes all repo values in the node-removal transaction,
// including malformed values that cannot pass the normal write validator.
func (s *Store) removeRepoSettingsTx(tx *sql.Tx, node, actor string) (bool, error) {
	ctx := context.Background()
	q := dbsettings.New(tx)
	all, err := q.RepoSettingValues(ctx, node)
	if err != nil {
		return false, err
	}
	if len(all) == 0 {
		return false, nil
	}
	if !actorAllowed(actor, "rule") {
		return false, reject("%s cannot remove node settings", actor)
	}
	if err := org.BumpSettingsRevision(tx); err != nil {
		return false, err
	}
	for _, r := range all {
		if err = q.DeleteRepoSettingValue(ctx, dbsettings.DeleteRepoSettingValueParams{Key: r.Key, Scope: node, Item: r.Item}); err != nil {
			return false, err
		}
	}
	return true, nil
}
