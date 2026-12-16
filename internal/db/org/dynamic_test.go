package org

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestAssignableAgentsOmitTombstonesTheCTOAndBots(t *testing.T) {
	q, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES
		('b','Beta','',0,0,0),('a','Alpha','merger',0,0,0),('c','CTO','cto',0,0,0),('x','Bot','bot',0,0,0),('g','Gone','',0,0,1)`)

	agents, err := AssignableAgents(db)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range agents {
		got = append(got, a.ID+"|"+a.DisplayName+"|"+a.Role)
	}
	checkRows(t, got, []string{"a|Alpha|merger", "b|Beta|"})

	for id, want := range map[string]bool{"b": true, "c": false, "x": false, "g": false} {
		assignable, err := q.AssignableAgentExists(context.Background(), id)
		if err != nil || assignable != want {
			t.Errorf("AssignableAgentExists(%q) = %v, %v; want %v", id, assignable, err, want)
		}
	}
}

func TestAgentIsLiveRefusesATombstonedAgent(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('live','live','',0,0,0),('gone','gone','',0,0,1)`)

	for _, tc := range []struct {
		id   string
		want bool
	}{{"live", true}, {"gone", false}, {"missing", false}} {
		got, err := AgentIsLive(db, tc.id)
		if err != nil || got != tc.want {
			t.Errorf("AgentIsLive(%q) = %v, %v; want %v", tc.id, got, err, tc.want)
		}
	}
}

func TestRepoLeadDisplayNameNamesTheLeadThenFallsBack(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES('lead','Lead Name','',0,0)`)
	exec(t, db, `INSERT INTO repos(id,display_name,lead_agent_id,created_at,updated_at) VALUES('led','Led','lead',0,0),('ghost','Ghost','gone',0,0),('none','None',NULL,0,0)`)

	for _, tc := range []struct{ repo, want string }{
		{"led", "Lead Name"},
		{"ghost", "gone"},
		{"none", "unassigned Agent"},
	} {
		got, err := RepoLeadDisplayName(db, tc.repo)
		if err != nil || got != tc.want {
			t.Errorf("RepoLeadDisplayName(%q) = %q, %v; want %q", tc.repo, got, err, tc.want)
		}
	}
	if _, err := RepoLeadDisplayName(db, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing repo error = %v; want sql.ErrNoRows", err)
	}
}

func TestMergerAndLeadSeatReadsFollowTheRegisteredSession(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO repos(id,display_name,created_at,updated_at,merger_session) VALUES('r','r',0,0,'merger-1')`)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at,lead_session) VALUES('a','a','',0,0,'lead-1')`)

	if n, err := RegisteredMergers(db); err != nil || n != 1 {
		t.Fatalf("RegisteredMergers = %d, %v; want 1", n, err)
	}
	for session, want := range map[string]bool{"merger-1": true, "lead-1": false} {
		got, err := RunsMerger(db, session)
		if err != nil || got != want {
			t.Errorf("RunsMerger(%q) = %v, %v; want %v", session, got, err, want)
		}
	}
	for session, want := range map[string]bool{"lead-1": true, "merger-1": false} {
		got, err := LeadSeatHeld(db, session)
		if err != nil || got != want {
			t.Errorf("LeadSeatHeld(%q) = %v, %v; want %v", session, got, err, want)
		}
	}
}
