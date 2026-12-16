package mcpserver

// The message read tool: agent_messages_find (tool redesign task 2b).

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

type roMessagesFindIn struct {
	ID           string `json:"id"`
	Message      string `json:"message"`
	BodyCursor   string `json:"body_cursor"`
	MaxBytes     int    `json:"max_bytes"`
	File         string `json:"file"`
	FileCursor   string `json:"file_cursor"`
	Conversation string `json:"conversation"`
	With         string `json:"with"`
	Direction    string `json:"direction"`
	Since        string `json:"since"`
	Limit        int    `json:"limit"`
	Cursor       string `json:"cursor"`
	Detail       string `json:"detail"`
}

type roMessageRow struct {
	ID             string           `json:"id"`
	Conversation   string           `json:"conversation"`
	From           roSessionRefType `json:"from"`
	To             roSessionRefType `json:"to"`
	Type           string           `json:"type"`
	State          string           `json:"state"`
	DeliveryDetail string           `json:"delivery_detail,omitempty"`
	Time           string           `json:"time"`
	Ago            string           `json:"ago,omitempty"`
	Text           string           `json:"text"`
	Truncated      bool             `json:"truncated"`
	key            string
}

type roMessagesFindOut struct {
	Items          []roMessageRow   `json:"items"`
	Total          int              `json:"total"`
	NextCursor     string           `json:"next_cursor,omitempty"`
	Note           string           `json:"note,omitempty"`
	Message        *roMessageDetail `json:"message,omitempty"`
	NextBodyCursor string           `json:"next_body_cursor,omitempty"`
	BodyTruncated  bool             `json:"body_truncated"`
	Files          []roFileInfo     `json:"files,omitempty"`
	File           *roFileChunk     `json:"file,omitempty"`
}

// roMessageDetail is the single-message row of agent_messages_find.
type roMessageDetail struct {
	ID             string           `json:"id"`
	Conversation   string           `json:"conversation"`
	From           roSessionRefType `json:"from"`
	To             roSessionRefType `json:"to"`
	Type           string           `json:"type"`
	State          string           `json:"state"`
	DeliveryDetail string           `json:"delivery_detail,omitempty"`
	Time           string           `json:"time"`
	Ago            string           `json:"ago,omitempty"`
	Text           string           `json:"text"`
	Truncated      bool             `json:"truncated"`
	Body           string           `json:"body"`
	// Notes are agent-net's notes on the messages the body cites by ID
	// (decision 0121). They are agent-net's text, never part of the body.
	Notes []string `json:"notes,omitempty"`
}

type roMessageGetIn struct {
	Message    string `json:"message"`
	BodyCursor string `json:"body_cursor"`
	MaxBytes   int    `json:"max_bytes"`
	// File names one attachment to read as text. FileCursor continues it.
	File       string `json:"file"`
	FileCursor string `json:"file_cursor"`
}

type roMessageGetOut struct {
	Message        roMessageDetail `json:"message"`
	NextBodyCursor string          `json:"next_body_cursor,omitempty"`
	BodyTruncated  bool            `json:"body_truncated"`
	Files          []roFileInfo    `json:"files,omitempty"`
	File           *roFileChunk    `json:"file,omitempty"`
}

// roFileInfo is one attachment named by the message's manifest.
type roFileInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// roFileChunk is one page of an attachment. A binary file has no text.
type roFileChunk struct {
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	Type           string `json:"type"`
	Text           string `json:"text,omitempty"`
	NextFileCursor string `json:"next_file_cursor,omitempty"`
}

// The daemon filters, pages and fetches (ServeRead); the handlers forward.
func addMessageReadTools(s *mcp.Server, call Caller) {
	roAdd(s, "agent_messages_find", func(ctx context.Context, _ *mcp.CallToolRequest, in roMessagesFindIn) (*mcp.CallToolResult, roMessagesFindOut, error) {
		out, err := roForward[roMessagesFindOut](ctx, call, protocol.MethodMessagesFind, in)
		return nil, out, err
	})
}

func roFindMessages(ctx context.Context, call Caller, in roMessagesFindIn) (roMessagesFindOut, error) {
	if in.Message == "" && in.ID != "" {
		in.Message = in.ID
	}
	if in.Message != "" {
		getOut, err := roGetMessage(ctx, call, roMessageGetIn{
			Message:    in.Message,
			BodyCursor: in.BodyCursor,
			MaxBytes:   in.MaxBytes,
			File:       in.File,
			FileCursor: in.FileCursor,
		})
		if err != nil {
			return roMessagesFindOut{}, err
		}
		return roMessagesFindOut{
			Items: []roMessageRow{{
				ID:             getOut.Message.ID,
				Conversation:   getOut.Message.Conversation,
				From:           getOut.Message.From,
				To:             getOut.Message.To,
				Type:           getOut.Message.Type,
				State:          getOut.Message.State,
				DeliveryDetail: getOut.Message.DeliveryDetail,
				Time:           getOut.Message.Time,
				Ago:            getOut.Message.Ago,
				Text:           getOut.Message.Text,
				Truncated:      getOut.Message.Truncated,
			}},
			Total:          1,
			Message:        &getOut.Message,
			NextBodyCursor: getOut.NextBodyCursor,
			BodyTruncated:  getOut.BodyTruncated,
			Files:          getOut.Files,
			File:           getOut.File,
		}, nil
	}
	direction := in.Direction
	if direction == "" {
		direction = "any"
	}
	switch direction {
	case "in", "out", "any":
	default:
		return roMessagesFindOut{}, fmt.Errorf("direction must be in, out or any, not %q. Example: {\"direction\":\"in\"}", in.Direction)
	}
	full, err := roDetail(in.Detail)
	if err != nil {
		return roMessagesFindOut{}, err
	}
	maxBytes, err := roMaxBytes(in.MaxBytes)
	if err != nil {
		return roMessagesFindOut{}, err
	}
	limit, err := roLimit(in.Limit)
	if err != nil {
		return roMessagesFindOut{}, err
	}
	var since time.Time
	if in.Since != "" {
		since, err = time.Parse(time.RFC3339, in.Since)
		if err != nil {
			return roMessagesFindOut{}, fmt.Errorf("since must be an RFC 3339 time, not %q. Example: {\"since\":\"2026-01-01T12:00:00Z\"}", in.Since)
		}
	}
	caller, err := roWhoAmI(ctx)
	if err != nil {
		return roMessagesFindOut{}, err
	}
	filters := roFilterKey(struct {
		Conversation, With, Direction, Since, Detail string
	}{in.Conversation, in.With, direction, in.Since, in.Detail})
	after, err := roDecodeCursor(in.Cursor, "agent_messages_find", caller.SessionID, filters)
	if err != nil {
		return roMessagesFindOut{}, err
	}
	// Names are also used to resolve peer names to session IDs.
	agents, listErr := roAgentList(ctx, call)
	names := roNames(agents, caller.Sessions)
	peer := in.With
	var peerIDs []string
	if listErr != nil {
		peer = ""
	} else {
		for id, name := range names {
			if strings.EqualFold(name, in.With) && in.With != "" {
				peerIDs = append(peerIDs, id)
			}
		}
	}
	messages, err := roAllMessages(ctx, call, in.Conversation, peer, peerIDs)
	if err != nil {
		return roMessagesFindOut{}, err
	}

	rows := make([]roMessageRow, 0, len(messages))
	for _, message := range messages {
		if direction == "in" && message.To != caller.SessionID || direction == "out" && message.From != caller.SessionID {
			continue
		}
		if in.With != "" && !roMessageWith(message, in.With, names) {
			continue
		}
		if !since.IsZero() && message.CreatedAt.Before(since) {
			continue
		}
		var text string
		var truncated bool
		if full {
			var next int
			text, next = roChunk(message.Body, 0, maxBytes)
			truncated = next < len(message.Body)
		} else {
			text, truncated = roPreview(message.Body, 200)
		}
		rows = append(rows, roMessageRow{
			ID: message.ID, Conversation: message.ConversationID,
			From: roSessionRef(message.From, roName(names, message.From, message.FromName)),
			To:   roSessionRef(message.To, roName(names, message.To, "")),
			Type: message.Type, State: message.State, DeliveryDetail: message.DeliveryDetail,
			Time: roTimeText(message.CreatedAt), Ago: roAgoText(message.CreatedAt),
			Text: text, Truncated: truncated,
			key: fmt.Sprintf("%020d|%s", message.CreatedAt.UnixNano(), message.ID),
		})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return roMessageKey(rows[i]) > roMessageKey(rows[j])
	})
	page, next := roWindow(rows, limit, after, true, roMessageKey)
	out := roMessagesFindOut{Items: page, Total: len(rows)}
	if next != "" {
		out.NextCursor = roEncodeCursor(roCursor{Tool: "agent_messages_find", Caller: caller.SessionID, Filters: filters, After: next})
		out.Note = roPageNote("messages")
	}
	return out, nil
}

func roMessageKey(row roMessageRow) string { return row.key }

// roLoadMessage is the one message read. agent_messages_find goes through it
// for a single message.
func roLoadMessage(ctx context.Context, call Caller, id string) (protocol.MessageResult, error) {
	raw, err := call(ctx, "message_status", map[string]any{"message_id": id})
	if err != nil {
		return protocol.MessageResult{}, err
	}
	var result protocol.MessageResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return protocol.MessageResult{}, err
	}
	return result, nil
}

func roMessageWith(message protocol.Message, wanted string, names map[string]string) bool {
	if message.From == wanted || message.To == wanted {
		return true
	}
	for _, candidate := range []string{message.FromName, names[message.From], names[message.To]} {
		if candidate != "" && strings.EqualFold(candidate, wanted) {
			return true
		}
	}
	return false
}

// roAllMessages reads this session's messages a gateway page at a time, so the
// filters can be applied to the whole snapshot.
func roAllMessages(ctx context.Context, call Caller, conversation, peer string, peerIDs []string) ([]protocol.Message, error) {
	var out []protocol.Message
	seen := map[string]bool{}
	offset := 0
	for page := 0; page < 200; page++ {
		raw, err := call(ctx, "messages", map[string]any{"conversation_id": conversation, "peer": peer, "peer_ids": peerIDs, "limit": 200, "offset": offset})
		if err != nil {
			return nil, err
		}
		var result struct {
			Messages []protocol.Message `json:"messages"`
			Total    int                `json:"total"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		added := 0
		for _, message := range result.Messages {
			if seen[message.ID] {
				continue
			}
			seen[message.ID] = true
			out = append(out, message)
			added++
		}
		if len(result.Messages) == 0 || added == 0 || len(out) >= result.Total || offset+len(result.Messages) >= result.Total {
			break
		}
		offset += len(result.Messages)
		if len(out) >= roMaxMessages {
			break
		}
	}
	return out, nil
}

// roMaxBytes is the byte limit of one body chunk: the default when unset, and
// refused outside the range the catalog declares.
func roMaxBytes(n int) (int, error) {
	if n == 0 {
		return 8192, nil
	}
	if n < 256 || n > 16384 {
		return 0, fmt.Errorf("max_bytes must be between 256 and 16384. Example: {\"max_bytes\":8192}")
	}
	return n, nil
}

func roGetMessage(ctx context.Context, call Caller, in roMessageGetIn) (roMessageGetOut, error) {
	if strings.TrimSpace(in.Message) == "" {
		return roMessageGetOut{}, fmt.Errorf("message is required. Example: {\"message\":\"m_1234\"}")
	}
	maxBytes, err := roMaxBytes(in.MaxBytes)
	if err != nil {
		return roMessageGetOut{}, err
	}
	caller, err := roWhoAmI(ctx)
	if err != nil {
		return roMessageGetOut{}, err
	}
	result, err := roLoadMessage(ctx, call, in.Message)
	if err != nil {
		return roMessageGetOut{}, err
	}
	message := result.Message
	if message.ID == "" {
		return roMessageGetOut{}, fmt.Errorf("unknown message %q", in.Message)
	}
	version := message.CreatedAt.UTC().Format(time.RFC3339Nano)
	filters := "message=" + message.ID + ";version=" + version
	after, err := roDecodeCursor(in.BodyCursor, "agent_messages_find", caller.SessionID, filters)
	if err != nil {
		return roMessageGetOut{}, err
	}
	offset := 0
	if after != "" {
		offset, err = strconv.Atoi(after)
		if err != nil || offset < 0 || offset > len(message.Body) {
			return roMessageGetOut{}, fmt.Errorf("the body cursor is stale or unknown for message %q: call again without body_cursor", message.ID)
		}
	}
	chunk, next := roChunk(message.Body, offset, maxBytes)
	text, truncated := roPreview(message.Body, 200)
	// The list names both parties from the agent list; the by-id read must
	// agree with it, so a rename shows its current name, not the name stored
	// when the message was sent.
	agents, listErr := roAgentList(ctx, call)
	if listErr != nil {
		agents = nil
	}
	names := roNames(agents, caller.Sessions)
	out := roMessageGetOut{
		Message: roMessageDetail{
			ID: message.ID, Conversation: message.ConversationID,
			From: roSessionRef(message.From, roName(names, message.From, message.FromName)),
			To:   roSessionRef(message.To, roName(names, message.To, "")),
			Type: message.Type, State: message.State, DeliveryDetail: message.DeliveryDetail,
			Time: roTimeText(message.CreatedAt), Ago: roAgoText(message.CreatedAt),
			Text: text, Truncated: truncated, Body: chunk, Notes: message.CitedNotes,
		},
		BodyTruncated: next < len(message.Body),
	}
	if next < len(message.Body) {
		out.NextBodyCursor = roEncodeCursor(roCursor{Tool: "agent_messages_find", Caller: caller.SessionID, Filters: filters, After: strconv.Itoa(next)})
	}
	for _, f := range message.Files {
		out.Files = append(out.Files, roFileInfo{Name: f.Name, Size: f.Size})
	}
	if in.File == "" && in.FileCursor != "" {
		return roMessageGetOut{}, fmt.Errorf("file_cursor needs file. Example: {\"message\":%q,\"file\":\"notes.md\"}", message.ID)
	}
	if in.File != "" {
		out.File, err = roReadFile(ctx, call, caller.SessionID, message, in, maxBytes)
		if err != nil {
			return roMessageGetOut{}, err
		}
	}
	return out, nil
}

// roReadFile reads one page of an attachment through the daemon, which checks
// that the caller is the receiver and reads only its own inbox folder.
func roReadFile(ctx context.Context, call Caller, caller string, message protocol.Message, in roMessageGetIn, maxBytes int) (*roFileChunk, error) {
	var entry *protocol.FileEntry
	for i := range message.Files {
		if message.Files[i].Name == in.File {
			entry = &message.Files[i]
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("message %s has no file named %q. The files are listed in files", message.ID, in.File)
	}
	// The hash in the cursor makes it stale if the file ever changes.
	filters := "message=" + message.ID + ";file=" + entry.Name + ";sha256=" + entry.SHA256
	after, err := roDecodeCursor(in.FileCursor, "agent_messages_find", caller, filters)
	if err != nil {
		return nil, err
	}
	var offset int64
	if after != "" {
		if offset, err = strconv.ParseInt(after, 10, 64); err != nil || offset < 0 {
			return nil, fmt.Errorf("the file cursor is stale or unknown for %q: call again without file_cursor", entry.Name)
		}
	}
	raw, err := call(ctx, "message_file", protocol.MessageFileRequest{MessageID: message.ID, File: entry.Name, Offset: offset, MaxBytes: maxBytes})
	if err != nil {
		return nil, err
	}
	var page protocol.MessageFileResult
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, err
	}
	chunk := &roFileChunk{Name: page.Name, Size: page.Size, Type: page.Type, Text: page.Text}
	if page.NextOffset > 0 {
		chunk.NextFileCursor = roEncodeCursor(roCursor{Tool: "agent_messages_find", Caller: caller, Filters: filters, After: strconv.FormatInt(page.NextOffset, 10)})
	}
	return chunk, nil
}
