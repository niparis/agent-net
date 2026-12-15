package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// Words the owner typed to a peer pass the gates that once looked only in
// the CTO chat.
func TestOwnerWordsTypedToAPeerPassTheCTOGates(t *testing.T) {
	r := newCTOPermissionRig(t)
	ctx := context.Background()
	_, peerID := helloPi(t, r.n, "peer", t.TempDir(), false)
	r.n.d.rememberOwnerPrompt(peerID, "ok: let garden merge its PRs, protect the fixture provider and resume the stuck loop")

	if _, err := r.ctoApply(map[string]any{"rules": []string{"Bash(gh pr merge:*)"}, "targets": []string{r.name}, "owner_words": "let garden merge its PRs"}); err != nil {
		t.Fatalf("permission_apply: %v", err)
	}

	raw := json.RawMessage(`{"area":"protected_providers","protected_providers":["fixture"],"reason":"test","owner_words":"protect the fixture provider"}`)
	if _, err := r.n.d.runCTOTool(ctx, "settings_change", raw); err != nil {
		t.Fatalf("owner-only setting: %v", err)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.g.dir, "gateway.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO agent_loops(node,paused) VALUES('stuck',1)`); err != nil {
		t.Fatal(err)
	}
	raw = json.RawMessage(`{"area":"operator","method":"loop_resume","arguments":{"node":"stuck","owner_words":"resume the stuck loop"}}`)
	if _, err := r.n.d.runCTOTool(ctx, "settings_change", raw); err != nil {
		t.Fatalf("loop_resume: %v", err)
	}
}

// A gateway that cannot be asked is not the same answer as words the owner
// never typed: they may have typed them on another machine.
func TestCTOOwnerWordsSayWhenTheGatewayCannotBeAsked(t *testing.T) {
	r := newQueuedRig(t)
	r.setCTONative(t, "cto-native")
	r.d.cfg.testGatewayCall = nil
	_, err := r.d.claimedOwnerWords(context.Background(), "forge cleanup rule")
	if err == nil || !strings.Contains(err.Error(), "gateway could not be asked") || strings.Contains(err.Error(), "was not found in what the owner typed") {
		t.Fatalf("want the gateway error, got %v", err)
	}
}
