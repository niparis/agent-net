package gateway

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

var deliveryNodeKeys = map[string]string{
	protocol.SettingWorkerSandbox:    "workers.sandbox_level",
	protocol.SettingTestsBeforeMerge: "delivery.tests_before_merge",
	protocol.SettingMergeAuthority:   "delivery.merge_authority",
	protocol.SettingJudgeConsumers:   "charter.judge_consumers",
	protocol.SettingDeployRule:       "delivery.deploy_rule",
	protocol.SettingAutonomy:         "charter.autonomy_mode",
	protocol.SettingWakeOnMessage:    "charter.wake_on_message",
	protocol.SettingLoopEvery:        "loop.every",
	protocol.SettingLoopPrompt:       "loop.prompt",
	protocol.SettingLoopMode:         "loop.mode",
	protocol.SettingLoopPlan:         "loop.plan",
}

// nodeEffectiveSettings overlays effective values so legacy graph consumers get
// the same rules even when the source is now a network setting.
func nodeEffectiveSettings(snap settings.Snapshot, name, maturity string, existing map[string]string) map[string]string {
	if existing == nil {
		existing = map[string]string{}
	}
	defaults := protocol.DefaultsForMaturity(maturity)
	base := map[string]string{protocol.SettingTestsBeforeMerge: defaults.TestsBeforeMerge, protocol.SettingMergeAuthority: defaults.MergeAuthority, protocol.SettingJudgeConsumers: defaults.JudgeConsumers, protocol.SettingDeployRule: defaults.DeployRule, protocol.SettingAutonomy: protocol.AutonomyOff, protocol.SettingWakeOnMessage: protocol.WakeOnMessageOn, protocol.SettingWorkerSandbox: defaults.WorkerSandbox, protocol.SettingLoopEvery: "0s", protocol.SettingLoopPrompt: "", protocol.SettingLoopMode: protocol.LoopModeAlways, protocol.SettingLoopPlan: ""}
	for old, key := range deliveryNodeKeys {
		e, err := snap.Resolve(key, settings.Where{Repo: name})
		if err != nil {
			continue
		}
		var value string
		if json.Unmarshal(e.Value, &value) != nil {
			continue
		}
		if _, explicit := existing[old]; explicit || value != base[old] {
			existing[old] = value
		}
	}
	return existing
}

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

func deliveryValue(snap settings.Snapshot, key, repo string) (string, error) {
	e, err := snap.Resolve(key, settings.Where{Repo: repo})
	if err != nil {
		return "", err
	}
	var result string
	if err = json.Unmarshal(e.Value, &result); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return result, nil
}

// removeRepoSettingsTx removes all repo values in the node-removal transaction,
// including malformed values that cannot pass the normal write validator.
func (s *Store) removeRepoSettingsTx(tx *sql.Tx, node, actor string) (bool, error) {
	rows, err := tx.Query(`SELECT key,item,value FROM setting_values WHERE level='repo' AND scope=? ORDER BY key,item`, node)
	if err != nil {
		return false, err
	}
	type row struct{ key, item, value string }
	var all []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.key, &r.item, &r.value); err != nil {
			rows.Close()
			return false, err
		}
		all = append(all, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(all) == 0 {
		return false, nil
	}
	if !actorAllowed(actor, "rule") {
		return false, reject("%s cannot remove node settings", actor)
	}
	rev, err := settingsRevision(tx)
	if err != nil {
		return false, err
	}
	rev++
	for i, r := range all {
		if _, err = tx.Exec(`DELETE FROM setting_values WHERE key=? AND level='repo' AND scope=? AND item=?`, r.key, node, r.item); err != nil {
			return false, err
		}
		if _, err = tx.Exec(`INSERT INTO setting_history(revision,seq,key,level,scope,item,old_value,new_value,actor,reason,cause,at) VALUES(?,?,?,'repo',?,?,?,NULL,?,'remove architect','write',?)`, rev, i+1, r.key, node, r.item, r.value, actor, s.now().UnixNano()); err != nil {
			return false, err
		}
	}
	return true, nil
}
