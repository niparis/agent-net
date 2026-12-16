package gateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

const (
	hiddenItemsKey       = "hidden_items"
	keepHiddenSessionFor = 30 * 24 * time.Hour
	maxHiddenItems       = 10000
	maxHiddenItemLength  = 256
)

// HiddenItems reads the owner's network-wide TUI visibility preference.
// Entries for sessions that have ended and stayed offline for 30 days are
// removed; an online session keeps its entry regardless of its age.
func (s *Store) HiddenItems() (protocol.HiddenItems, error) {
	s.hiddenMu.Lock()
	defer s.hiddenMu.Unlock()

	var items protocol.HiddenItems
	if _, err := stateJSON(s.db, hiddenItemsKey, &items); err != nil {
		return protocol.HiddenItems{}, err
	}
	items, err := cleanHiddenItems(items)
	if err != nil {
		return protocol.HiddenItems{}, err
	}

	rows, err := dbsessions.On(s.db).UnarchivedSessionStates(stmtCtx, protocol.OwnerHarness)
	if err != nil {
		return protocol.HiddenItems{}, err
	}
	type sessionState struct {
		online   bool
		lastSeen int64
	}
	known := make(map[string]sessionState, len(items.Sessions))
	wanted := make(map[string]bool, len(items.Sessions))
	for _, id := range items.Sessions {
		wanted[id] = true
	}
	for _, r := range rows {
		if wanted[r.ID] {
			known[r.ID] = sessionState{online: r.Online != 0, lastSeen: r.LastSeen}
		}
	}

	cut := s.now().Add(-keepHiddenSessionFor).UnixNano()
	kept := items.Sessions[:0]
	for _, id := range items.Sessions {
		state, ok := known[id]
		if !ok || !state.online && state.lastSeen < cut {
			continue
		}
		kept = append(kept, id)
	}
	if len(kept) != len(items.Sessions) {
		items.Sessions = kept
		if err := s.writeHiddenItems(items); err != nil {
			return protocol.HiddenItems{}, err
		}
	}
	return items, nil
}

// SetHiddenItems replaces the owner's network-wide TUI visibility preference.
func (s *Store) SetHiddenItems(items protocol.HiddenItems) (protocol.HiddenItems, error) {
	clean, err := cleanHiddenItems(items)
	if err != nil {
		return protocol.HiddenItems{}, err
	}
	s.hiddenMu.Lock()
	defer s.hiddenMu.Unlock()
	if err := s.writeHiddenItems(clean); err != nil {
		return protocol.HiddenItems{}, err
	}
	// The agents list, the machines and the network map, and the workers panel
	// show the hidden items.
	s.bumpStateTopics(protocol.TopicAgents, protocol.TopicNodes, protocol.TopicWorkers, protocol.TopicGraph)
	return clean, nil
}

func (s *Store) writeHiddenItems(items protocol.HiddenItems) error {
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return stateSet(s.db, hiddenItemsKey, string(raw), s.now().UnixNano())
}

func cleanHiddenItems(items protocol.HiddenItems) (protocol.HiddenItems, error) {
	cleanList := func(kind string, in []string) ([]string, error) {
		if len(in) > maxHiddenItems {
			return nil, fmt.Errorf("too many hidden %s", kind)
		}
		seen := make(map[string]bool, len(in))
		out := make([]string, 0, len(in))
		for _, value := range in {
			value = strings.TrimSpace(value)
			if value == "" || len(value) > maxHiddenItemLength || strings.IndexFunc(value, unicode.IsControl) >= 0 {
				return nil, fmt.Errorf("invalid hidden %s entry", strings.TrimSuffix(kind, "s"))
			}
			if !seen[value] {
				seen[value] = true
				out = append(out, value)
			}
		}
		sort.Strings(out)
		return out, nil
	}
	var err error
	items.Sessions, err = cleanList("sessions", items.Sessions)
	if err != nil {
		return protocol.HiddenItems{}, err
	}
	items.Nodes, err = cleanList("nodes", items.Nodes)
	if err != nil {
		return protocol.HiddenItems{}, err
	}
	return items, nil
}
