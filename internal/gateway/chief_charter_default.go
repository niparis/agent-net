package gateway

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/protocol"
)

// chiefDefaultCharter is the agent-level charter of the chief of staff. The
// owner asked on 2026-11-28 that the chief's charter ship with agent-net, so a
// new or reset chief needs no hand edits (decision 0201). There is no purpose:
// the agent level does not take it. The chief runs as on_request, so the global
// workers_code line never reaches it.
var chiefDefaultCharter = []struct{ attr, value string }{
	{"accepts", "Requests from agents that need the owner, as messages. Each one the chief can answer, it answers. Each one only the owner can decide goes to him in the chief's chat as one line with a recommendation."},
	{"refuses", "Design, review or technical implementation discussions (route them to the owning lead or the CTO); deletion, money, secrets and weaker security (owner consent only); product and roadmap decisions."},
	{"escalate", "Deletion, money, secrets and weaker security: one line to the owner in the chief's chat, with a recommendation."},
	{"work_mode", protocol.WorkModeOnRequest},
}

// chiefDefaultCharterActor names the seed in the charter and graph history.
const chiefDefaultCharterActor = "agent-net default"

// seedChiefCharterTx fills the empty fields of agent's charter with
// chiefDefaultCharter. A field that has a value keeps it. An agent that is not
// live gets nothing. It runs inside the transaction that names the chief, so a
// refused chief_set writes nothing.
func seedChiefCharterTx(tx *sql.Tx, agent string, now int64) error {
	if agent == "" {
		return nil
	}
	var live bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, agent).Scan(&live); err != nil {
		return err
	}
	if !live {
		return nil
	}
	for _, f := range chiefDefaultCharter {
		var has bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM charter_values WHERE level='agent' AND scope=? AND attr=?)`, agent, f.attr).Scan(&has); err != nil {
			return err
		}
		if has {
			continue
		}
		if err := setAgentCharterTx(tx, agent, f.attr, f.value, chiefDefaultCharterActor, now); err != nil {
			return err
		}
	}
	return nil
}
