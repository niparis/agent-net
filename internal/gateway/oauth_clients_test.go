package gateway

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// A client that waits for approval is not an app: the owner's operations and
// the token issuer ignore it, whatever its ID.
func TestRegisteredClientIsNotAnApp(t *testing.T) {
	t.Parallel()
	s, c, h := oauthFixture(t)
	client := oauthRegister(t, h)
	var id string
	if err := s.db.QueryRow(`SELECT id FROM apps WHERE client_id=?`, client).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssueToken(id, "access", time.Hour); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("token for a registered client: %v", err)
	}
	if err := s.RenameApp(id, "named"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("rename: %v", err)
	}
	if err := s.SetAppGrant(id, "mcp server demo", false); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("ungrant: %v", err)
	}
	if err := s.RevokeApp(id); err != nil {
		t.Fatal(err)
	}
	var state string
	var revoked sql.NullInt64
	if err := s.db.QueryRow(`SELECT state,revoked_at FROM apps WHERE id=?`, id).Scan(&state, &revoked); err != nil || state != "registered" || revoked.Valid {
		t.Errorf("revoke touched a registered client: %s %v %v", state, revoked, err)
	}
	if apps, err := s.ListApps(); err != nil || len(apps) != 0 {
		t.Errorf("apps: %+v %v", apps, err)
	}

	// Approval replaces the registered row with the app, which keeps its client data.
	_, pending := oauthPage(t, oauthAuthorize(h, client, nil))
	if err := s.ApprovePending(pending, "now an app", c.t); err != nil {
		t.Fatal(err)
	}
	apps, err := s.ListApps()
	if err != nil || len(apps) != 1 || apps[0].Name != "now an app" || apps[0].ClientID != client {
		t.Errorf("apps after approval: %+v %v", apps, err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM apps WHERE client_id=?`, client).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("rows for the client after approval: %d %v", rows, err)
	}
}
