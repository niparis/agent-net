package gateway

import (
	"encoding/json"
	"net/http"

	"github.com/niparis/agent-net/internal/protocol"
)

const timeZoneSettingsKey = "owner.time_zone"

// timeZoneSetting reads the owner's display time zone. The default is auto:
// the zone of the owner's own machine.
func (s *Store) timeZoneSetting() (protocol.TimeZoneSettings, error) {
	var name string
	set, err := ownerJSON(s.db, timeZoneSettingsKey, &name)
	if err != nil {
		return protocol.TimeZoneSettings{}, err
	}
	if !set {
		return protocol.TimeZoneSettings{Name: protocol.TimeZoneAuto}, nil
	}
	clean, err := protocol.NormalizeTimeZone(name)
	if err != nil {
		// A value written by hand and not a zone name means auto.
		return protocol.TimeZoneSettings{Name: protocol.TimeZoneAuto}, nil
	}
	return protocol.TimeZoneSettings{Name: clean}, nil
}

func (g *Gateway) handleTimeZoneSettings(w http.ResponseWriter, r *http.Request) {
	node, ok := g.nodeAuthed(r)
	if !ok {
		http.Error(w, "unauthorized", 401)
		return
	}
	if r.Method == http.MethodGet {
		out, err := g.store.timeZoneSetting()
		writeJSON(w, out, err)
		return
	}
	var in protocol.TimeZoneSettings
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
		http.Error(w, "bad time zone setting", 400)
		return
	}
	name, err := protocol.NormalizeTimeZone(in.Name)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	err = g.store.setOwner(timeZoneSettingsKey, name, ownerWriteActor(r))
	if err == nil {
		g.store.Event("timezone.set", node, "", "", name)
	}
	writeJSON(w, protocol.TimeZoneSettings{Name: name}, err)
}
