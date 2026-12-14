package daemon

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/integrations"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestScanJudgeObject(t *testing.T) {
	for _, tc := range []struct {
		name       string
		text       string
		stopAtZero bool
		wantEnd    int
		wantDepth  int
		wantQuoted bool
	}{
		{"escaped quote stays in the string", `{"a":"x\"}y"}`, true, 13, 0, false},
		{"nested object ends at the outer brace", `{"a":{"b":1}} tail`, true, 13, 0, false},
		{"first outer object stops the scan", `{"a":1} {"b":2}`, true, 7, 0, false},
		{"open object reports no end", `{"a":`, true, -1, 1, false},
		{"full scan passes the first outer brace", `{"a":1} {"b":2`, false, -1, 1, false},
		{"truncated nested object", `{"a":{"b":1}`, false, -1, 1, false},
		{"unterminated string", `{"a":"abc`, false, -1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end, depth, quoted := scanJudgeObject(tc.text, tc.stopAtZero)
			if end != tc.wantEnd || depth != tc.wantDepth || quoted != tc.wantQuoted {
				t.Errorf("scanJudgeObject(%q, %v) = %d, %d, %v; want %d, %d, %v",
					tc.text, tc.stopAtZero, end, depth, quoted, tc.wantEnd, tc.wantDepth, tc.wantQuoted)
			}
		})
	}
}

func TestJudgeCLISpecs(t *testing.T) {
	for _, h := range []string{"claude", "pi", "agy"} {
		if _, ok := judgeCLISpecs[h]; !ok {
			t.Errorf("no CLI spec for %s", h)
		}
	}
	for h, spec := range judgeCLISpecs {
		want := ""
		if h == "agy" {
			want = "-p="
		}
		if spec.promptFlag != want {
			t.Errorf("%s promptFlag = %q, want %q", h, spec.promptFlag, want)
		}
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '"+difficultyScoresJSON+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(judgeCLISpecs["claude"].baseArgs)
	a := NewDifficultyAssessor(Config{HarnessPaths: map[string]string{"claude": script}}, DifficultySources{})
	if _, err := a.runJudgeCLI(context.Background(), "claude", "", dir, "prompt", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(judgeCLISpecs["claude"].baseArgs, before) {
		t.Errorf("runJudgeCLI changed the claude base arguments: %q, want %q", judgeCLISpecs["claude"].baseArgs, before)
	}
}

func TestDoRemoteCTOSettingsHeadersAndErrors(t *testing.T) {
	var got http.Header
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if r.URL.Path != "/v1/cto-settings" {
			t.Errorf("path = %q, want /v1/cto-settings", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "not allowed here")
	}))
	t.Cleanup(srv.Close)
	c := integrations.Client{URL: srv.URL, Token: "test-token"}

	resp, err := doRemoteCTOSettings(context.Background(), c, http.MethodGet, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got.Get("Authorization") != "Bearer test-token" || got.Get("Content-Type") != "" || got.Get(protocol.OwnerActorHeader) != "" {
		t.Errorf("GET headers = %v, want only Authorization", got)
	}

	resp, err = doRemoteCTOSettings(context.Background(), c, http.MethodPut, strings.NewReader("{}"), "owner-actor")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got.Get("Authorization") != "Bearer test-token" || got.Get("Content-Type") != "application/json" || got.Get(protocol.OwnerActorHeader) != "owner-actor" {
		t.Errorf("PUT headers = %v, want Authorization, Content-Type and the actor", got)
	}

	status = http.StatusBadGateway
	_, err = doRemoteCTOSettings(context.Background(), c, http.MethodGet, nil, "")
	if want := "gateway answered 502 Bad Gateway: not allowed here"; err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}

func TestEndCTOConversationUpdatesMatchingColumn(t *testing.T) {
	for _, harness := range []string{"claude", "codex"} {
		t.Run(harness, func(t *testing.T) {
			other := "claude"
			if harness == "claude" {
				other = "codex"
			}
			d := ctoStateDaemon(t)
			add := func(session, h, text string) {
				t.Helper()
				if _, err := d.st.db.Exec(`INSERT INTO cto_actions(session_id,harness,text,at) VALUES(?,?,?,1)`, session, h, text); err != nil {
					t.Fatal(err)
				}
			}
			add("", harness, "blank own")
			add("", other, "blank other")
			add("native", harness, "kept own")

			if err := d.endCTOConversation(harness, 42); err != nil {
				t.Fatal(err)
			}

			var graphAfter, claudeGraphAfter int64
			if err := d.st.db.QueryRow(`SELECT graph_after,claude_graph_after FROM cto WHERE id=1`).Scan(&graphAfter, &claudeGraphAfter); err != nil {
				t.Fatal(err)
			}
			gotCol, otherCol := graphAfter, claudeGraphAfter
			if harness == "claude" {
				gotCol, otherCol = claudeGraphAfter, graphAfter
			}
			if gotCol != 42 || otherCol != 0 {
				t.Errorf("%s columns: own = %d, other = %d; want own 42, other 0", harness, gotCol, otherCol)
			}

			rows, err := d.st.db.Query(`SELECT text FROM cto_actions ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var texts []string
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				texts = append(texts, s)
			}
			if want := []string{"blank other", "kept own"}; !slices.Equal(texts, want) {
				t.Errorf("actions = %q, want %q", texts, want)
			}
		})
	}
}
