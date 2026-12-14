package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's CTO timeline is read through session_text on the CTO session, so
// the TUI uses the same owner method as for any other session.
// Each entry carries the text the box shows; graph actions carry the
// cto_action tool name, and a harness failure carries cto_error.
func (d *Daemon) ctoTextPage(ctx context.Context, q protocol.TextQuery) (protocol.TextPage, error) {
	// Every read gives the newest page: the timeline is merged from two
	// sources, so it takes no cursor back.
	events, err := d.ctoEvents(ctx, 0)
	if err != nil {
		return protocol.TextPage{}, err
	}
	var page protocol.TextPage
	for _, raw := range events.Messages {
		if e, ok := ctoTextEntry(raw); ok {
			page.Entries = append(page.Entries, e)
		}
	}
	for _, a := range events.Actions {
		page.Entries = append(page.Entries, protocol.TextEntry{Cursor: "action:" + strconv.FormatInt(a.ID, 10), Time: a.At / int64(time.Millisecond),
			Role: protocol.RoleAssistant, Tool: "cto_action", Text: a.Text})
	}
	sort.SliceStable(page.Entries, func(i, j int) bool { return page.Entries[i].Time < page.Entries[j].Time })
	// A harness that gives no cursor of its own gets the entry's place.
	for i := range page.Entries {
		if page.Entries[i].Cursor == "" {
			page.Entries[i].Cursor = strconv.Itoa(i)
		}
	}
	if events.Next > 0 {
		page.Newer = strconv.Itoa(events.Next)
	}
	page = sanitizePage(page, q)
	page.SessionID, page.Harness = q.SessionID, "cto"
	return page, nil
}

// ctoTextEntry turns one harness message into a timeline entry.
func ctoTextEntry(raw json.RawMessage) (protocol.TextEntry, bool) {
	var v struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Tool    string          `json:"tool"`
		Cursor  string          `json:"cursor"`
		Error   json.RawMessage `json:"error"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Time struct {
			Created int64 `json:"created"`
		} `json:"time"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return protocol.TextEntry{}, false
	}
	out := protocol.TextEntry{Cursor: v.Cursor, Time: v.Time.Created, Role: v.Type, Tool: v.Tool}
	if len(v.Error) > 0 && string(v.Error) != "null" {
		var e struct {
			Message string `json:"message"`
			Name    string `json:"name"`
			Data    struct {
				Message string `json:"message"`
			} `json:"data"`
		}
		var text string
		if json.Unmarshal(v.Error, &e) == nil {
			text = firstNonEmpty(firstNonEmpty(e.Message, e.Data.Message), firstNonEmpty(e.Name, string(v.Error)))
		} else {
			text = string(v.Error)
		}
		out.Role, out.Tool, out.Text = protocol.RoleAssistant, "cto_error", text
		return out, true
	}
	if !protocol.ValidRole(v.Type) {
		return protocol.TextEntry{}, false
	}
	out.Text = v.Text
	for _, p := range v.Content {
		if p.Type == "text" {
			out.Text += p.Text
		}
	}
	return out, strings.TrimSpace(out.Text) != ""
}

// ctoOnThisNode tells whether this daemon holds the registered CTO session. A
// machine that hosted it before the owner moved it keeps the old local ID, and
// must relay instead of starting a second CTO. When the gateway cannot answer,
// the local record is the best information there is.
func (d *Daemon) ctoOnThisNode(ctx context.Context) bool {
	on, _ := d.ctoNodeMatch(ctx)
	return on
}

// ctoNodeMatch is ctoOnThisNode with whether the gateway answered. A cached
// answer is only kept when it is known, so a failed read stays a best guess.
func (d *Daemon) ctoNodeMatch(ctx context.Context) (bool, bool) {
	data, err := d.call(ctx, "query.agents", protocol.QueryAgents{IncludeOwners: true, Harness: "cto"})
	if err != nil {
		return true, false
	}
	var r protocol.AgentsResult
	if json.Unmarshal(data, &r) != nil {
		return true, false
	}
	for _, a := range r.Agents {
		if a.Harness == "cto" {
			return a.NodeID == d.cfg.NodeID, true
		}
	}
	return true, true
}

// ctoTextQuery answers session_text for the CTO session. handled is false when
// the query is for another session.
func (d *Daemon) ctoTextQuery(ctx context.Context, q protocol.TextQuery) (bool, protocol.TextPage, error) {
	id := d.ctoSessionID()
	if q.SessionID == protocol.CTONodeName {
		if id == "" {
			return true, protocol.TextPage{}, errors.New("the CTO session is not registered; retry after the gateway reconnects")
		}
		q.SessionID = id
	}
	if id == "" || q.SessionID != id {
		return false, protocol.TextPage{}, nil
	}
	// The session text poll reads the timeline every second; only a move of
	// the CTO to another machine changes the answer, so it is kept briefly.
	if !d.ctoOnThisNodeCached(ctx) {
		return false, protocol.TextPage{}, nil
	}
	page, err := d.ctoTextPage(ctx, q)
	if err != nil {
		return true, protocol.TextPage{}, err
	}
	page.SessionID, page.Harness = id, "cto"
	return true, page, nil
}

// ctoEnterQuery answers session_enter for the CTO session. handled is false
// when the query is for another session.
func (d *Daemon) ctoEnterQuery(ctx context.Context, q protocol.EnterRequest, viaGateway bool) (bool, protocol.EnterPlan, error) {
	id := d.ctoSessionID()
	registered := false
	if q.SessionID == protocol.CTONodeName {
		if id == "" {
			// A fresh install has no network row for the CTO, and pressing c is
			// the first thing that asks for it. cto_enter registers it, so
			// register here and then plan instead of waiting for a reconnect,
			// which registers nothing. A CTO that already runs on another
			// machine is not moved by a keypress: this machine gets its
			// session from the next snapshot.
			if !d.ctoOnThisNode(ctx) {
				return true, protocol.EnterPlan{}, errors.New("the CTO runs on another machine; this machine has not listed its session yet. Try again in a moment")
			}
			if err := d.registerCTOSession(ctx); err != nil {
				return true, protocol.EnterPlan{}, fmt.Errorf("the CTO could not be registered with the gateway: %w. Check that the gateway is reachable, then try again", err)
			}
			id = d.ctoSessionID()
			if id == "" {
				return true, protocol.EnterPlan{}, errors.New("the gateway did not register the CTO session. Check that the gateway is reachable, then try again")
			}
			registered = true
		}
		q.SessionID = id
	}
	if id == "" || q.SessionID != id {
		return false, protocol.EnterPlan{}, nil
	}
	// A just-registered session is on this node by construction.
	if !registered && !d.ctoOnThisNode(ctx) {
		return false, protocol.EnterPlan{}, nil
	}
	plan, err := d.ctoEnter(ctx)
	if err != nil {
		return true, plan, err
	}
	// The CTO's view is a coding session's, on either harness.
	return true, d.sessionView(q, ctoViewName, viaGateway, claudePlanEnv(plan)), nil
}
