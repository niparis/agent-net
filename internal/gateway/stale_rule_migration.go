package gateway

import (
	"database/sql"
	"strings"
)

// staleRuleSentence is the global rule that sent agents to agent_permission_propose.
// Decision 0198 removed that tool, so the rule named a tool that no longer exists.
const staleRuleSentence = "When you need a permission, propose it at once with agent_permission_propose; never ask first whether to propose it."

// staleRuleMigration is only a marker: the work is removeStaleRuleTx.
const staleRuleMigration = `SELECT 1 /* remove the stale permission rule (decision 0199) */;`

// staleRuleMarker finds staleRuleMigration in the list.
const staleRuleMarker = "remove the stale permission rule (decision 0199)"

// staleRuleActor names the removal in the charter and graph history.
const staleRuleActor = "agent-net"

// removeStaleRuleTx takes the stale sentence out of every stored charter value
// and keeps the other items of each value. A value that held only the sentence
// is deleted. Each change is recorded in the graph history.
func removeStaleRuleTx(tx *sql.Tx, now int64) error {
	type stored struct{ level, scope, attr, value string }
	rows, err := tx.Query(`SELECT level,scope,attr,value FROM charter_values WHERE instr(value,?)>0`, staleRuleSentence)
	if err != nil {
		return err
	}
	var hit []stored
	for rows.Next() {
		var v stored
		if err := rows.Scan(&v.level, &v.scope, &v.attr, &v.value); err != nil {
			rows.Close()
			return err
		}
		hit = append(hit, v)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range hit {
		next := withoutSentence(v.value, staleRuleSentence)
		if err := putCharterValueTx(tx, v.level, v.scope, v.attr, next, staleRuleActor, now); err != nil {
			return err
		}
		if err := recordStaleRuleTx(tx, v.level, v.scope, v.attr, v.value, next, now); err != nil {
			return err
		}
	}
	return nil
}

// recordStaleRuleTx writes the change to the history with the type each level
// uses, so it shows with the other changes of that level.
func recordStaleRuleTx(tx *sql.Tx, level, scope, attr, old, next string, now int64) error {
	switch level {
	case "agent":
		return graphRecord(tx, "agent_charter", scope, attr, old, next, staleRuleActor, now)
	case "repo":
		return graphRecord(tx, "charter", scope, attr, old, next, staleRuleActor, now)
	}
	return graphRecord(tx, "level_charter", scope, level+":"+attr, old, next, staleRuleActor, now)
}

// withoutSentence removes sentence from a charter value. Items are joined by
// ";" or by new lines, so the separator on one side of the sentence goes with
// it. Each pass removes one occurrence and shortens the value, so it ends.
func withoutSentence(value, sentence string) string {
	for {
		i := strings.Index(value, sentence)
		if i < 0 {
			return value
		}
		head := strings.TrimRight(value[:i], " \t\r\n;")
		tail := strings.TrimLeft(value[i+len(sentence):], " \t\r\n;")
		switch {
		case head == "":
			value = tail
		case tail == "":
			value = head
		default:
			value = head + "; " + tail
		}
	}
}
