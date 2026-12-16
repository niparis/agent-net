package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	dbsettings "github.com/niparis/agent-net/internal/db/settings"
	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's own values (integrations, profiles, scores, floors, the CTO title
// and so on) are network settings under "owner." (see standard.yaml). A read is
// one point lookup; a write goes through the settings path. The snapshot sent
// to the machines leaves them out.
const ownerKeyPrefix = "owner."

// ownerRaw reads the stored JSON of an owner value. ok is false when the owner
// never set it.
func ownerRaw(q dbsettings.DBTX, key string) (raw string, ok bool, err error) {
	raw, err = dbsettings.New(q).NetworkOwnerValue(context.Background(), key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return raw, err == nil, err
}

// ownerJSON and stateJSON decode a stored value into v, and say whether one was
// stored. v is left alone when none was.
func ownerJSON(q dbsettings.DBTX, key string, v any) (bool, error) {
	raw, ok, err := ownerRaw(q, key)
	return decodeStored(raw, ok, err, v)
}

func stateJSON(q dbsettings.RowQueryer, key string, v any) (bool, error) {
	raw, err := dbsettings.GatewayStateValue(q, key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return decodeStored(raw, err == nil, err, v)
}

func decodeStored(raw string, ok bool, err error, v any) (bool, error) {
	if err != nil || !ok {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), v)
}

// setOwner stores an owner value, encoded as JSON, as one settings revision. A
// value that equals the stored one writes nothing. A nil value removes it, so
// the owner is "not set" again. actor is who the write acts as; the settings
// check refuses an owner-only value unless it is the owner or the CTO on the
// owner's words.
func (s *Store) setOwner(key string, v any, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed, err := s.setOwnerTx(tx, key, v, actor)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.settingsNotify()
	}
	return nil
}

// setOwnerTx writes an owner value inside tx and says whether it changed. The
// caller commits, then runs settingsNotify when it changed.
func (s *Store) setOwnerTx(tx *sql.Tx, key string, v any, actor string) (bool, error) {
	c := SettingsChange{Key: key, Level: "network", Scope: "network", Delete: v == nil}
	old, had, err := ownerRaw(tx, key)
	if err != nil || (v == nil && !had) {
		return false, err
	}
	if had {
		c.Expect = json.RawMessage(old)
	}
	if v != nil {
		if c.Value, err = json.Marshal(v); err != nil {
			return false, err
		}
	}
	res, err := s.writeSettingsTx(tx, []SettingsChange{c}, actor)
	if err != nil {
		return false, err
	}
	return res.changed, nil
}

// ownerWriteActor is who an HTTP owner-value write acts as. The daemon sets it
// after its local checks; a request without it is the owner's own path.
func ownerWriteActor(r *http.Request) string {
	if actor := strings.TrimSpace(r.Header.Get(protocol.OwnerActorHeader)); actor != "" {
		return actor
	}
	return "owner"
}
