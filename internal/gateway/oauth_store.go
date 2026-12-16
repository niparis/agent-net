package gateway

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"

	dbapps "github.com/niparis/agent-net/internal/db/apps"
	"github.com/niparis/agent-net/internal/protocol"
)

const (
	oauthPendingTTL   = 10 * time.Minute
	oauthCodeTTL      = 2 * time.Minute
	oauthClientLimit  = 200
	oauthPendingLimit = 20
)

var ErrOAuthTooManyTries = errors.New("too many tries")
var errOAuthLimit = errors.New("limit reached")
var errOAuthInvalidGrant = errors.New("invalid grant")

type oauthClient struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
}

// OAuthPending is the information the owner can inspect before approval.
type OAuthPending struct {
	ID, UserCode, ClientID, ClientName, RedirectURI, RedirectHost, Resource string
	CreatedAt, ExpiresAt                                                    time.Time
}

func oauthRandom(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func oauthUserCode() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		b[i] = alphabet[n.Int64()]
	}
	return string(b), nil
}
func oauthContains(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func (s *Store) registerOAuthClient(c oauthClient, now time.Time, source string) (oauthClient, error) {
	var err error
	c.ClientID, err = oauthRandom(32)
	if err != nil {
		return c, err
	}
	c.ClientIDIssuedAt = now.Unix()
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return c, err
	}
	grants, err := json.Marshal(c.GrantTypes)
	if err != nil {
		return c, err
	}
	responses, err := json.Marshal(c.ResponseTypes)
	if err != nil {
		return c, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	// A client the owner did not approve within the hour is forgotten. An
	// approved client is an app and stays.
	if err = q.SweepRegisteredApps(stmtCtx, now.Add(-time.Hour).UnixNano()); err != nil {
		return c, err
	}
	var count int64
	if count, err = q.RegistrationAttemptsSince(stmtCtx, dbapps.RegistrationAttemptsSinceParams{Source: source, At: now.Add(-time.Hour).UnixNano()}); err != nil {
		return c, err
	}
	if count >= 5 {
		return c, errOAuthLimit
	}
	if count, err = q.RegisteredAppCount(stmtCtx); err != nil {
		return c, err
	}
	if count >= oauthClientLimit {
		// A full pool gives up the registered client that came first.
		if err = q.DeletePendingOfOldestRegisteredApp(stmtCtx); err != nil {
			return c, err
		}
		if err = q.DeleteOldestRegisteredApp(stmtCtx); err != nil {
			return c, err
		}
	}
	// The row is not an app yet: it has no name. Every reader of apps skips
	// state 'registered'.
	if err = q.InsertRegisteredApp(stmtCtx, dbapps.InsertRegisteredAppParams{
		ID:                      protocol.NewID("app"),
		ClientID:                c.ClientID,
		ClientName:              c.ClientName,
		RedirectUris:            string(uris),
		CreatedAt:               now.UnixNano(),
		GrantTypes:              string(grants),
		ResponseTypes:           string(responses),
		TokenEndpointAuthMethod: c.TokenEndpointAuthMethod,
		Source:                  source,
	}); err != nil {
		return c, err
	}
	if err = q.DeleteOutdatedRegistrationAttempts(stmtCtx, now.Add(-time.Hour).UnixNano()); err != nil {
		return c, err
	}
	if err = q.RecordRegistrationAttempt(stmtCtx, dbapps.RecordRegistrationAttemptParams{Source: source, At: now.UnixNano()}); err != nil {
		return c, err
	}
	return c, tx.Commit()
}
func oauthReadClient(q *dbapps.Queries, id string) (oauthClient, error) {
	var c oauthClient
	row, err := q.ClientByClientID(stmtCtx, id)
	if err != nil {
		return c, err
	}
	c.ClientID, c.ClientName, c.TokenEndpointAuthMethod = row.ClientID, row.ClientName, row.TokenEndpointAuthMethod
	for _, pair := range []struct {
		raw string
		dst *[]string
	}{{row.RedirectUris, &c.RedirectURIs}, {row.GrantTypes, &c.GrantTypes}, {row.ResponseTypes, &c.ResponseTypes}} {
		if err = json.Unmarshal([]byte(pair.raw), pair.dst); err != nil {
			return c, err
		}
	}
	c.ClientIDIssuedAt = time.Unix(0, row.CreatedAt).Unix()
	return c, nil
}

type oauthPendingRequest struct {
	ID, UserCode, ClientID, ClientName, RedirectURI, Challenge, State, Resource, Status, AppID string
	CreatedAt, ExpiresAt                                                                       time.Time
}

func (s *Store) newOAuthPending(clientID, redirect, challenge, state, resource, source string, now time.Time) (oauthPendingRequest, error) {
	var p oauthPendingRequest
	tx, err := s.db.Begin()
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	if err = q.SweepRegisteredApps(stmtCtx, now.Add(-time.Hour).UnixNano()); err != nil {
		return p, err
	}
	client, err := oauthReadClient(q, clientID)
	if err != nil {
		return p, err
	}
	if !oauthContains(client.RedirectURIs, redirect) || !oauthContains(client.GrantTypes, "authorization_code") || !oauthContains(client.ResponseTypes, "code") {
		return p, errOAuthInvalidGrant
	}
	if err = q.DeleteExpiredPending(stmtCtx, now.UnixNano()); err != nil {
		return p, err
	}
	p = oauthPendingRequest{ClientID: clientID, ClientName: client.ClientName, RedirectURI: redirect, Challenge: challenge, State: state, Resource: resource, Status: "pending", CreatedAt: now, ExpiresAt: now.Add(oauthPendingTTL)}
	if err = oauthPendingQuota(q, clientID, source); err != nil {
		return p, err
	}
	p.ID, err = oauthRandom(16)
	if err != nil {
		return p, err
	}
	for {
		p.UserCode, err = oauthUserCode()
		if err != nil {
			return p, err
		}
		var exists int64
		if exists, err = q.PendingUserCodeCount(stmtCtx, dbapps.PendingUserCodeCountParams{UserCode: p.UserCode, ExpiresAt: now.UnixNano()}); err != nil {
			return p, err
		}
		if exists == 0 {
			break
		}
	}
	if err = q.InsertPending(stmtCtx, dbapps.InsertPendingParams{
		ID:            p.ID,
		UserCode:      p.UserCode,
		ClientID:      p.ClientID,
		RedirectUri:   p.RedirectURI,
		CodeChallenge: p.Challenge,
		State:         p.State,
		Resource:      p.Resource,
		CreatedAt:     p.CreatedAt.UnixNano(),
		ExpiresAt:     p.ExpiresAt.UnixNano(),
		Status:        p.Status,
		Source:        source,
	}); err != nil {
		return p, err
	}
	return p, tx.Commit()
}

// oauthPendingQuota enforces the shared pending pool within the caller's transaction.
func oauthPendingQuota(q *dbapps.Queries, clientID, source string) error {
	clientCount, err := q.PendingOfClientCount(stmtCtx, clientID)
	if err != nil {
		return err
	}
	sourceCount, err := q.PendingOfSourceCount(stmtCtx, source)
	if err != nil {
		return err
	}
	if clientCount >= 3 || sourceCount >= 3 {
		return errOAuthLimit
	}
	count, err := q.PendingCount(stmtCtx)
	if err != nil {
		return err
	}
	if count >= oauthPendingLimit {
		if err := q.DeleteOldestPending(stmtCtx); err != nil {
			return err
		}
	}
	return nil
}

// PendingByUserCode looks up a live request. Five misses per source in ten
// minutes block further lookups until the oldest miss expires.
func (s *Store) PendingByUserCode(code, source string, now time.Time) (OAuthPending, error) {
	var p OAuthPending
	tx, err := s.db.Begin()
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	cutoff := now.Add(-10 * time.Minute).UnixNano()
	if err = q.DeleteOutdatedCodeMisses(stmtCtx, cutoff); err != nil {
		return p, err
	}
	count, err := q.CodeMissesSince(stmtCtx, dbapps.CodeMissesSinceParams{Source: source, At: cutoff})
	if err != nil {
		return p, err
	}
	if count >= 5 {
		return p, ErrOAuthTooManyTries
	}
	normalized := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	row, err := q.PendingByUserCode(stmtCtx, dbapps.PendingByUserCodeParams{UserCode: normalized, ExpiresAt: now.UnixNano()})
	if errors.Is(err, sql.ErrNoRows) {
		if err = q.RecordCodeMiss(stmtCtx, dbapps.RecordCodeMissParams{Source: source, At: now.UnixNano()}); err != nil {
			return p, err
		}
		if err = tx.Commit(); err != nil {
			return p, err
		}
		if count+1 >= 5 {
			return p, ErrOAuthTooManyTries
		}
		return p, sql.ErrNoRows
	}
	if err != nil {
		return p, err
	}
	p.ID, p.UserCode, p.ClientID = row.ID, row.UserCode, row.ClientID
	p.ClientName, p.RedirectURI, p.Resource = row.ClientName.String, row.RedirectUri, row.Resource
	u, err := url.Parse(p.RedirectURI)
	if err != nil {
		return p, err
	}
	p.RedirectHost = u.Hostname()
	p.CreatedAt = time.Unix(0, row.CreatedAt)
	p.ExpiresAt = time.Unix(0, row.ExpiresAt)
	return p, tx.Commit()
}

// ApprovePending atomically creates a bot app and approves a live request.
func (s *Store) ApprovePending(id, name string, now time.Time, ownerSession ...string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	row, err := q.PendingForApproval(stmtCtx, dbapps.PendingForApprovalParams{ID: id, ExpiresAt: now.UnixNano()})
	if err != nil {
		return err
	}
	clientID, clientName, redirect := row.ClientID, row.ClientName.String, row.RedirectUri
	// This is the same record as CreateApp, in the approval transaction so a
	// failed or racing approval cannot leave an app without an approval. The new
	// row copies the client columns of the registered row of the client. A
	// registered row is replaced by the app.
	appID := protocol.NewID("app")
	if err = q.InsertApprovedApp(stmtCtx, dbapps.InsertApprovedAppParams{
		ID:         appID,
		Name:       name,
		ClientID:   clientID,
		ClientName: clientName,
		CreatedAt:  now.UnixNano(),
		ClientID_2: clientID,
	}); err != nil {
		return err
	}
	if err = q.DeleteRegisteredAppOfClient(stmtCtx, clientID); err != nil {
		return err
	}
	if err = q.ApprovePending(stmtCtx, dbapps.ApprovePendingParams{AppID: appID, ApprovedAt: now.UnixNano(), ID: id}); err != nil {
		return err
	}
	if len(ownerSession) > 0 && ownerSession[0] != "" {
		u, err := url.Parse(redirect)
		if err != nil {
			return err
		}
		text := fmt.Sprintf("Connected: %s (%s, %s). If this was not you, revoke it in Settings.", safeAppLog(name), safeAppLog(clientName), safeAppLog(u.Hostname()))
		s.logf("apps.connected", "app", id, "text", text)
	}
	return tx.Commit()
}

// RefusePending refuses a live request without creating an app.
func (s *Store) RefusePending(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := dbapps.On(tx).RefusePending(stmtCtx, dbapps.RefusePendingParams{ID: id, ExpiresAt: s.now().UnixNano()})
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (s *Store) oauthStatus(id string, now time.Time) (string, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	var p oauthPendingRequest
	pending, err := q.PendingState(stmtCtx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "expired", "", nil
	}
	if err != nil {
		return "", "", err
	}
	p.ClientID, p.RedirectURI, p.Challenge = pending.ClientID, pending.RedirectUri, pending.CodeChallenge
	p.State, p.Status, p.AppID = pending.State, pending.Status, pending.AppID
	if pending.ExpiresAt <= now.UnixNano() {
		return "expired", "", nil
	}
	if p.Status != "approved" {
		return p.Status, "", nil
	}
	// Older gateways could issue more than one code for a pending approval.
	// Any successful exchange consumes the entire approval, including those codes.
	consumed, err := q.SupersededCodeUsed(stmtCtx, id)
	if err != nil {
		return "", "", err
	}
	if consumed {
		return "used", "", nil
	}
	active, err := q.ActiveAppCount(stmtCtx, p.AppID)
	if err != nil {
		return "", "", err
	}
	if active == 0 {
		return "refused", "", nil
	}
	var code string
	latest, err := q.LatestCodeOfPending(stmtCtx, id)
	if err == nil {
		if latest.UsedAt.Valid {
			return "used", "", nil
		}
		if latest.ExpiresAt <= now.UnixNano() || latest.RetryCode == "" {
			return "expired", "", nil
		}
		code = latest.RetryCode
	} else if errors.Is(err, sql.ErrNoRows) {
		code, err = oauthRandom(32)
		if err != nil {
			return "", "", err
		}
		if err = q.InsertCode(stmtCtx, dbapps.InsertCodeParams{
			Hash:          hashHex(code),
			PendingID:     id,
			AppID:         p.AppID,
			ClientID:      p.ClientID,
			RedirectUri:   p.RedirectURI,
			CodeChallenge: p.Challenge,
			ExpiresAt:     now.Add(oauthCodeTTL).UnixNano(),
			RetryCode:     code,
		}); err != nil {
			return "", "", err
		}
	} else {
		return "", "", err
	}

	u, err := url.Parse(p.RedirectURI)
	if err != nil {
		return "", "", err
	}
	query := u.Query()
	query.Set("code", code)
	if p.State != "" {
		query.Set("state", p.State)
	} else {
		query.Del("state")
	}
	u.RawQuery = query.Encode()
	if err = tx.Commit(); err != nil {
		return "", "", err
	}
	return "approved", u.String(), nil
}

func (s *Store) exchangeOAuthCode(code, clientID, redirect, verifier string, now time.Time) (string, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	stored, err := q.CodeByHash(stmtCtx, hashHex(code))
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthInvalidGrant
	}
	if err != nil {
		return "", "", err
	}
	if clientID != stored.ClientID || redirect != stored.RedirectUri {
		return "", "", errOAuthInvalidGrant
	}
	if stored.UsedAt.Valid {
		// Revoke descendants of the replayed authorization code.
		if err = q.DeleteFamilyUnusedTokens(stmtCtx, hashHex(code)); err != nil {
			return "", "", err
		}
		if err = tx.Commit(); err != nil {
			return "", "", err
		}
		return "", "", errOAuthInvalidGrant
	}
	consumed, err := q.SupersededCodeUsed(stmtCtx, stored.PendingID)
	if err != nil {
		return "", "", err
	}
	if consumed {
		return "", "", errOAuthInvalidGrant
	}
	if stored.ExpiresAt <= now.UnixNano() || !validOAuthVerifier(verifier) || oauthPKCE(verifier) != stored.CodeChallenge {
		return "", "", errOAuthInvalidGrant
	}
	client, err := oauthReadClient(q, clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthInvalidGrant
	}
	if err != nil {
		return "", "", err
	}
	family := hashHex(code)
	access, err := issueFamilyToken(tx, stored.AppID, family, "access", "oauth", now, time.Hour)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthInvalidGrant
	}
	if err != nil {
		return "", "", err
	}
	var refresh string
	if oauthContains(client.GrantTypes, "refresh_token") {
		refresh, err = issueFamilyToken(tx, stored.AppID, family, "refresh", "oauth", now, 90*24*time.Hour)
		if err != nil {
			return "", "", err
		}
	}
	if err = q.ConsumeCode(stmtCtx, dbapps.ConsumeCodeParams{UsedAt: now.UnixNano(), Hash: hashHex(code)}); err != nil {
		return "", "", err
	}
	if err = tx.Commit(); err != nil {
		return "", "", err
	}
	return access, refresh, nil
}
func (s *Store) refreshOAuth(raw, clientID string, now time.Time) (string, string, error) {
	stored, err := dbapps.On(s.db).RefreshClientOfToken(stmtCtx, dbapps.RefreshClientOfTokenParams{Hash: hashHex(raw), ExpiresAt: now.UnixNano()})
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthInvalidGrant
	}
	if err != nil {
		return "", "", err
	}
	if stored != clientID {
		return "", "", errOAuthInvalidGrant
	}
	client, err := oauthReadClient(dbapps.On(s.db), clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthInvalidGrant
	}
	if err != nil {
		return "", "", err
	}
	if !oauthContains(client.GrantTypes, "refresh_token") {
		return "", "", errOAuthInvalidGrant
	}
	access, refresh, err := s.RotateRefresh(raw, now)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthInvalidGrant
	}
	return access, refresh, err
}

// CleanupOAuth removes expired public listener records.
func (s *Store) CleanupOAuth(now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := dbapps.On(tx)
	// Forget the retry plaintext on expiry, but retain its hash as a tombstone
	// until the pending request expires so a poll cannot mint a replacement.
	if err = q.ClearExpiredRetryCodes(stmtCtx, now.UnixNano()); err != nil {
		return err
	}
	if err = q.DeleteExpiredPending(stmtCtx, now.UnixNano()); err != nil {
		return err
	}
	if err = q.DeleteOutdatedRegistrationAttempts(stmtCtx, now.Add(-time.Hour).UnixNano()); err != nil {
		return err
	}
	if err = q.DeleteExpiredCodes(stmtCtx, dbapps.DeleteExpiredCodesParams{ExpiresAt: now.UnixNano(), UsedBefore: now.Add(-90 * 24 * time.Hour).UnixNano()}); err != nil {
		return err
	}
	if err = q.SweepRegisteredApps(stmtCtx, now.Add(-time.Hour).UnixNano()); err != nil {
		return err
	}
	return tx.Commit()
}
