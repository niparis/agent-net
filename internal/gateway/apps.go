package gateway

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	dbapps "github.com/niparis/agent-net/internal/db/apps"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// App is an approved connected app. Kind is fixed when the app is created.
type App struct {
	ID           string
	Name         string
	Kind         string
	ClientID     string
	ClientName   string
	RedirectURIs []string
	CreatedAt    time.Time
	LastUsedAt   *time.Time
	RevokedAt    *time.Time
	Grants       []string
	// Names are the names a bot has acted under (decision 0118); ListApps fills them.
	Names []string
}

// appColumns names the columns of apps in the order a row is written by the
// test helpers. The statements themselves live in internal/db/apps.
const appColumns = "id, name, kind, client_id, client_name, redirect_uris, created_at, last_used_at, revoked_at, grants"

// appRow is one row of the apps columns. The domain package reads the same
// columns in each of its apps statements, so one struct serves them all.
type appRow struct {
	ID           string
	Name         string
	Kind         string
	ClientID     string
	ClientName   string
	RedirectUris string
	CreatedAt    int64
	LastUsedAt   sql.NullInt64
	RevokedAt    sql.NullInt64
	Grants       string
}

func appFromRow(r appRow) (App, error) {
	app := App{ID: r.ID, Name: r.Name, Kind: r.Kind, ClientID: r.ClientID, ClientName: r.ClientName}
	if err := json.Unmarshal([]byte(r.RedirectUris), &app.RedirectURIs); err != nil {
		return App{}, err
	}
	if err := json.Unmarshal([]byte(r.Grants), &app.Grants); err != nil {
		return App{}, err
	}
	app.CreatedAt = time.Unix(0, r.CreatedAt)
	if r.LastUsedAt.Valid {
		at := time.Unix(0, r.LastUsedAt.Int64)
		app.LastUsedAt = &at
	}
	if r.RevokedAt.Valid {
		at := time.Unix(0, r.RevokedAt.Int64)
		app.RevokedAt = &at
	}
	return app, nil
}

func newAppToken() (string, error) {
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes[:]), nil
}

func issueFamilyToken(tx *sql.Tx, appID, family, kind, purpose string, now time.Time, ttl time.Duration) (string, error) {
	raw, err := newAppToken()
	if err != nil {
		return "", err
	}
	q := dbapps.On(tx)
	result, err := q.IssueFamilyToken(stmtCtx, dbapps.IssueFamilyTokenParams{
		Hash:      hashHex(raw),
		Type:      kind,
		ExpiresAt: now.Add(ttl).UnixNano(),
		CreatedAt: now.UnixNano(),
		FamilyID:  family,
		Purpose:   purpose,
		ID:        appID,
	})
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", sql.ErrNoRows
	}
	if kind == "access" {
		if err := q.TrimAccessTokens(stmtCtx, appID); err != nil {
			return "", err
		}
	}
	return raw, nil
}

// appForToken also records the use, in the same transaction as validation.
func appForToken(tx *sql.Tx, raw, kind, purpose string, now time.Time) (App, error) {
	q := dbapps.On(tx)
	row, err := q.AppForToken(stmtCtx, dbapps.AppForTokenParams{
		Hash:      hashHex(raw),
		Type:      kind,
		Purpose:   purpose,
		ExpiresAt: now.UnixNano(),
	})
	if err != nil {
		return App{}, err
	}
	app, err := appFromRow(appRow(row))
	if err != nil {
		return App{}, err
	}
	if err := q.TouchAppUse(stmtCtx, dbapps.TouchAppUseParams{LastUsedAt: now.UnixNano(), ID: app.ID}); err != nil {
		return App{}, err
	}
	app.LastUsedAt = &now
	return app, nil
}

// AppForToken returns sql.ErrNoRows for unknown, expired or revoked tokens,
// including a token presented with the wrong type.
func (s *Store) AppForToken(raw, kind string, now time.Time) (App, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return App{}, err
	}
	defer tx.Rollback()
	app, err := appForToken(tx, raw, kind, "oauth", now)
	if err != nil {
		return App{}, err
	}
	if err := tx.Commit(); err != nil {
		return App{}, err
	}
	return app, nil
}

// RotateRefresh consumes a refresh token once and returns an access token
// (one hour) and a refresh token (90 days). Reuse revokes the token family.
func (s *Store) RotateRefresh(raw string, now time.Time) (access, refresh string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	row, err := q.RefreshTokenForApp(stmtCtx, hashHex(raw))
	if err != nil {
		return "", "", err
	}
	appID, family := row.AppID, row.FamilyID
	if row.UsedAt.Valid {
		if err = q.DeleteFamilyUnusedTokens(stmtCtx, family); err != nil {
			return "", "", err
		}
		if err = tx.Commit(); err != nil {
			return "", "", err
		}
		s.logf("oauth.refresh_replay", "app", appID)
		return "", "", sql.ErrNoRows
	}
	if row.ExpiresAt <= now.UnixNano() {
		return "", "", sql.ErrNoRows
	}
	// Each rotation leaves a used refresh hash, so the rotations of the last 24
	// hours are those rows. The window slides with the clock.
	var rotations int64
	if rotations, err = q.FamilyRotationsSince(stmtCtx, dbapps.FamilyRotationsSinceParams{FamilyID: family, Since: now.Add(-24 * time.Hour).UnixNano()}); err != nil {
		return "", "", err
	}
	if rotations >= 200 {
		if err = q.DeleteFamilyUnusedTokens(stmtCtx, family); err != nil {
			return "", "", err
		}
		if err = tx.Commit(); err != nil {
			return "", "", err
		}
		s.logf("oauth.refresh_rotation_limit", "app", appID)
		return "", "", sql.ErrNoRows
	}
	if err = q.MarkTokenUsed(stmtCtx, dbapps.MarkTokenUsedParams{UsedAt: now.UnixNano(), Hash: hashHex(raw)}); err != nil {
		return "", "", err
	}
	if err = q.TrimRefreshTokens(stmtCtx, appID); err != nil {
		return "", "", err
	}
	access, err = issueFamilyToken(tx, appID, family, "access", "oauth", now, time.Hour)
	if err != nil {
		return "", "", err
	}
	refresh, err = issueFamilyToken(tx, appID, family, "refresh", "oauth", now, 90*24*time.Hour)
	if err != nil {
		return "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return access, refresh, nil
}

// RevokeApp marks an app revoked and removes all its tokens atomically.
// Repeated revocation preserves the original revocation time.
func (s *Store) RevokeApp(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	if _, err := q.RevokeApp(stmtCtx, dbapps.RevokeAppParams{RevokedAt: s.now().UnixNano(), ID: id}); err != nil {
		return err
	}
	if err := q.DeleteAppTokens(stmtCtx, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	closeAppSessions(s, id)
	return nil
}

// RenameApp changes an active app's display name and its synthetic bot session.
func (s *Store) RenameApp(id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("name cannot be empty")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := dbapps.On(tx).RenameApp(stmtCtx, dbapps.RenameAppParams{Name: name, ID: id})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return errors.New("name in use")
		}
		return err
	}
	if n, e := result.RowsAffected(); e != nil {
		return e
	} else if n == 0 {
		return sql.ErrNoRows
	}
	if err = dbsessions.On(tx).RenameBotSessions(stmtCtx, dbsessions.RenameBotSessionsParams{Name: name, NativeID: id}); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return errors.New("name in use")
		}
		return err
	}
	return nil
}

// SetAppGrant adds or removes one grant of an active bot. A grant is "mcp
// server <name>": the bot may then use the allowed tools of that shared MCP
// server. Adding needs a registered server. Removing never checks, so a grant
// for a server that is gone can still be taken away.
func (s *Store) SetAppGrant(id, grant string, on bool) error {
	if on {
		name, ok := protocol.ParseMCPServerGrant(grant)
		if !ok {
			return reject("unknown grant %q: the only grant is %q", grant, protocol.MCPServerGrant("<server>"))
		}
		if _, found, err := s.MCPServer(name); err != nil {
			return err
		} else if !found {
			return reject("no MCP server named %q", name)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	row, err := q.AppKindAndGrants(stmtCtx, id)
	if err != nil {
		return err
	}
	if row.Kind != "bot" {
		return reject("only a bot can be granted a right; %s is an owner app", id)
	}
	var grants []string
	if err = json.Unmarshal([]byte(row.Grants), &grants); err != nil {
		return err
	}
	next := make([]string, 0, len(grants)+1)
	for _, g := range grants {
		if g != grant {
			next = append(next, g)
		}
	}
	if on {
		next = append(next, grant)
	}
	out, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err = q.SetAppGrants(stmtCtx, dbapps.SetAppGrantsParams{Grants: string(out), ID: id}); err != nil {
		return err
	}
	return tx.Commit()
}

// ListApps includes revoked apps, ordered by creation time and ID.
func (s *Store) ListApps() ([]App, error) {
	rows, err := dbapps.On(s.db).ApprovedApps(stmtCtx)
	if err != nil {
		return nil, err
	}
	apps := []App{}
	for _, row := range rows {
		app, err := appFromRow(appRow(row))
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	names, err := s.botNames()
	if err != nil {
		return nil, err
	}
	for i := range apps {
		apps[i].Names = names[apps[i].ID]
	}
	return apps, nil
}

// DeleteExpiredTokens removes expired tokens and refresh hashes used 90 days ago.
func (s *Store) DeleteExpiredTokens(now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	if err = q.DeleteExpiredTokens(stmtCtx, dbapps.DeleteExpiredTokensParams{Now: now.UnixNano(), UsedBefore: now.Add(-90 * 24 * time.Hour).UnixNano()}); err != nil {
		return err
	}
	if err = q.TrimRankedRefreshTokens(stmtCtx); err != nil {
		return err
	}
	return tx.Commit()
}
