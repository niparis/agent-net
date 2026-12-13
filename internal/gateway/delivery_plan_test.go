package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/sqlitecache"
)

// A dispatch pass runs after every relevant session report, so it must read the
// open work and not the history. The gateway keeps no planner statistics, so
// the plans on an empty file are the plans on a large one.
func TestDispatchPassReadsOpenWorkNotHistory(t *testing.T) {
	s, _ := newTestStore(t)
	g := &Gateway{store: s, conns: map[string]*nodeConn{}}
	var queries []string
	s.connector.SetObserver(func(st sqlitecache.Statement) {
		if strings.HasPrefix(st.Query, "SELECT") || strings.HasPrefix(st.Query, "WITH") {
			queries = append(queries, st.Query)
		}
	})
	g.dispatchStepTasks(context.Background())
	s.connector.SetObserver(nil)

	var all []string
	for _, q := range queries {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+q, make([]any, strings.Count(q, "?"))...)
		if err != nil {
			t.Fatalf("%v: %s", err, q)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		for _, line := range plan {
			// c is delivery_changes: every change ever made.
			if line == "SCAN c" || strings.HasPrefix(line, "SCAN c ") {
				t.Errorf("reads every change (%s):\n%s", line, q)
			}
			// Every open message of any type, to find the few requests.
			if strings.Contains(line, "messages_state (state=?)") {
				t.Errorf("reads every open message (%s):\n%s", line, q)
			}
			// The sessions to wake are named by the tasks.
			if strings.Contains(q, "s.online=0") && strings.HasPrefix(line, "SEARCH s ") && strings.Contains(line, "(online=?)") {
				t.Errorf("reads every offline session (%s):\n%s", line, q)
			}
		}
		all = append(all, plan...)
	}
	// Without this the offered session is found again for every online session.
	if !strings.Contains(strings.Join(all, "\n"), "MATERIALIZE offered") {
		t.Error("the offered session is not found once per task")
	}
}
