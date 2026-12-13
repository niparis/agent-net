package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

type fakeCTOSource struct {
	*fakeSource
	saved    protocol.CTOSettingsRequest
	settings protocol.CTOSettings
	sent     []string
	events   protocol.CTOEvents
	pages    map[int]protocol.CTOEvents
	fresh    int
	history  []protocol.CTOGraphChange
	undone   []int64
}

func (f *fakeCTOSource) CTOEnter(context.Context) (protocol.EnterPlan, error) {
	return protocol.EnterPlan{Argv: []string{"fake"}}, nil
}
func (f *fakeCTOSource) CTOSend(_ context.Context, text string) error {
	f.sent = append(f.sent, text)
	return nil
}
func (f *fakeCTOSource) SessionText(_ context.Context, q protocol.TextQuery) (protocol.TextPage, error) {
	if f.textFn != nil {
		return f.textFn(q)
	}
	events := f.events
	if q.Before != "" {
		if index, err := strconv.Atoi(q.Before); err == nil {
			if page, ok := f.pages[-index]; ok {
				events = page
			}
		}
	}
	return ctoPageForTest(events), nil
}

// ctoPageForTest is the page the daemon would answer for these events.
func ctoPageForTest(events protocol.CTOEvents) protocol.TextPage {
	page := protocol.TextPage{Harness: "cto"}
	type item struct {
		at         int64
		role, text string
		tool       string
	}
	var items []item
	for _, raw := range events.Messages {
		var v struct {
			Type    string          `json:"type"`
			Text    string          `json:"text"`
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
			continue
		}
		at := v.Time.Created * int64(time.Millisecond)
		if len(v.Error) > 0 && string(v.Error) != "null" {
			var e struct {
				Message string `json:"message"`
			}
			json.Unmarshal(v.Error, &e)
			items = append(items, item{at: at, role: protocol.RoleAssistant, text: e.Message, tool: "cto_error"})
			continue
		}
		text := v.Text
		for _, part := range v.Content {
			if part.Type == "text" {
				text += part.Text
			}
		}
		items = append(items, item{at: at, role: v.Type, text: text})
	}
	for _, a := range events.Actions {
		items = append(items, item{at: a.At, role: protocol.RoleAssistant, text: a.Text, tool: "cto_action"})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at < items[j].at })
	for _, it := range items {
		page.Entries = append(page.Entries, protocol.TextEntry{Time: it.at / int64(time.Millisecond), Role: it.role, Text: it.text, Tool: it.tool})
	}
	if events.Older > 0 {
		page.Older = strconv.Itoa(events.Older)
	}
	return page
}
func (f *fakeCTOSource) CTOSettings(context.Context) (protocol.CTOSettings, error) {
	if f.settings.Harness == "" && f.settings.Model == "" && f.settings.OpenCodeModel == "" && f.settings.ClaudeModel == "" && f.settings.Title == "" {
		return protocol.CTOSettings{Model: "fake/m1", Harness: "opencode", OpenCodeModel: "fake/m1"}, nil
	}
	return f.settings, nil
}
func (f *fakeCTOSource) SetCTOSettings(_ context.Context, req protocol.CTOSettingsRequest) (protocol.CTOSettings, error) {
	f.saved = req
	if req.Title != nil {
		f.settings.Title = *req.Title
	}
	if req.Harness != nil {
		f.settings.Harness = *req.Harness
	}
	if req.Model != nil {
		if f.settings.Harness == "claude" {
			f.settings.ClaudeModel = *req.Model
		} else {
			f.settings.OpenCodeModel = *req.Model
		}
		f.settings.Model = *req.Model
	}
	return f.settings, nil
}
func (f *fakeCTOSource) CTOGraphHistory(context.Context, int64) ([]protocol.CTOGraphChange, error) {
	return f.history, nil
}
func (f *fakeCTOSource) CTOUndo(_ context.Context, id int64) error {
	f.undone = append(f.undone, id)
	return nil
}
func (f *fakeCTOSource) CTONew(context.Context) error { f.fresh++; return nil }
func TestCTOPanePollAndEnter(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}, events: protocol.CTOEvents{Messages: []json.RawMessage{json.RawMessage(`{"type":"assistant","text":"hello"}`)}, Next: 1}}
	m := New(src)
	m.width = 80
	m.height = 24
	updated, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	if m.cto == nil || m.focus != focusCTO {
		t.Fatal("C did not focus the CTO box")
	}
	msg := m.ctoPollCmd()()
	updated, _ = m.update(msg)
	m = updated.(Model)
	if !strings.Contains(m.testView(), "fake/m1") || !strings.Contains(m.testView(), "hello") {
		t.Fatalf("missing model or reply:\n%s", m.testView())
	}
	updated, _ = m.update(tea.KeyPressMsg{Text: "question", Code: []rune("question")[0]})
	m = updated.(Model)
	updated, cmd := m.update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("Enter did not request the CTO plan")
	}
	if _, ok := cmd().(enterMsg); !ok {
		t.Fatal("Enter did not return an enter plan")
	}
	if len(src.sent) != 0 {
		t.Fatalf("the read-only box sent a message: %v", src.sent)
	}
	updated, _ = m.update(tea.KeyPressMsg{Code: ']', Mod: tea.ModCtrl})
	m = updated.(Model)
	if m.cto == nil || m.focus != focusSessions {
		t.Fatal("ctrl+] did not return focus to sessions")
	}
}

func TestCTOBoxBottomAlignsTheConversation(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}})
	m.width, m.height = 80, 24
	m.cto = &ctoState{messages: []string{"oldest", "newest"}}
	out := m.ctoView(80, 10)
	if len(out) != 10 {
		t.Fatalf("ctoView gave %d lines", len(out))
	}
	if !strings.Contains(out[len(out)-3], "newest") {
		t.Fatalf("newest line is not above the input:\n%s", strings.Join(out, "\n"))
	}
	if !strings.Contains(out[len(out)-4], "oldest") {
		t.Fatalf("oldest line is not above newest:\n%s", strings.Join(out, "\n"))
	}
	if strings.TrimSpace(strings.Trim(testOutput(out[1]), "│")) != "" {
		t.Fatalf("conversation starts at the top of the box:\n%s", strings.Join(out, "\n"))
	}
}

func TestCTOPaneNewConversationAndMap(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot(), graph: fakeGraph()}}
	m := New(src)
	m.width = 120
	m.height = 40
	m.mapOn = true
	m.mp.loaded = true
	updated, cmd := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	if m.mapOn || m.focus != focusCTO || !strings.Contains(m.testView(), "CTO") {
		t.Fatal("C did not focus the CTO on Sessions")
	}
	updated, cmd = m.update(tea.KeyPressMsg{Text: "n", Code: []rune("n")[0]})
	m = updated.(Model)
	if cmd != nil || !m.cto.confirming {
		t.Fatal("new conversation did not ask for confirmation")
	}
	updated, cmd = m.update(tea.KeyPressMsg{Text: "y", Code: []rune("y")[0]})
	m = updated.(Model)
	updated, _ = m.update(cmd())
	m = updated.(Model)
	if src.fresh != 1 {
		t.Fatal("new conversation not requested")
	}
	updated, _ = m.update(tea.KeyPressMsg{Code: ']', Mod: tea.ModCtrl})
	m = updated.(Model)
	if m.cto == nil || m.focus != focusSessions {
		t.Fatal("ctrl+] did not return to sessions")
	}
}

func TestCTOPaneShowsRecordedActions(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}, events: protocol.CTOEvents{Actions: []protocol.CTOAction{{ID: 1, Text: "sent to tenebrae-53: hello"}, {ID: 2, Text: "started worker shop"}, {ID: 3, Text: "read graph"}, {ID: 4, Text: "failed charter_set: no such node"}}}, history: []protocol.CTOGraphChange{{ID: 8, Kind: "charter", Node: "cogforge", Attr: "maturity", OldValue: "early", NewValue: "mature"}}}
	m := New(src)
	m.width = 80
	m.height = 24
	updated, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	v := strings.Join(m.cto.messages, "\n")
	for _, want := range []string{"sent to tenebrae-53", "started worker shop", "read graph", "failed charter_set"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
}

func TestCTOShowsUndoAndRefreshesMap(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot(), graph: fakeGraph()}, history: []protocol.CTOGraphChange{{ID: 2, Kind: "charter", Node: "cogforge", Attr: "purpose", NewValue: "x"}, {ID: 9, Kind: "charter", Node: "cogforge", Attr: "maturity", NewValue: "mature"}}}
	m := New(src)
	m.width = 120
	m.height = 40
	m.mapOn = true
	updated, cmd := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	m.mapOn = true
	updated, cmd = m.update(tea.KeyPressMsg{Text: "u", Code: []rune("u")[0]})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("undo not started")
	}
	updated, cmd = m.update(cmd())
	m = updated.(Model)
	if len(src.undone) != 1 || src.undone[0] != 9 {
		t.Fatalf("wrong undo: %v", src.undone)
	}
	if !strings.Contains(strings.Join(m.cto.messages, "\n"), "undid graph change") {
		t.Fatalf("undo not shown:\n%s", m.testView())
	}
	if cmd == nil || !m.mp.loading {
		t.Fatal("map not refreshed after undo")
	}
}

func TestCTOGraphChangeRefreshesOpenCard(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot(), graph: fakeGraph()}}
	m := New(src)
	m.width = 120
	m.height = 40
	m.mapOn = true
	updated, cmd := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	m.mapOn = true
	src.history = []protocol.CTOGraphChange{{ID: 5, Kind: "node", Node: "architect", NewValue: "architect"}}
	// The history is read when the graph topic moves; a poll alone keeps it.
	m.topicActive = true
	m.topicVersions = map[string]uint64{protocol.TopicGraph: 2}
	m.cto.polling = true
	updated, cmd = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	if cmd == nil || !m.mp.loading {
		t.Fatal("CTO graph change did not refresh map")
	}
}

func TestCTOPaneSanitizesConversation(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}, events: protocol.CTOEvents{Messages: []json.RawMessage{json.RawMessage(`{"type":"assistant","text":"bad\u001b[2Jtext"}`)}, Actions: []protocol.CTOAction{{Text: "sent: \x1b[2J"}}}}
	m := New(src)
	updated, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	if strings.Contains(m.testView(), "\x1b") {
		t.Fatal("terminal control escaped the CTO pane")
	}
}

func TestCTOActionOrderFollowsConversation(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}, events: protocol.CTOEvents{Messages: []json.RawMessage{json.RawMessage(`{"type":"user","text":"change it","time":{"created":1000}}`), json.RawMessage(`{"type":"assistant","content":[{"type":"text","text":"done"}],"time":{"created":3000}}`)}, Actions: []protocol.CTOAction{{Text: "sent to peer: hello", At: 2500000000}}}, history: []protocol.CTOGraphChange{{Kind: "charter", Node: "node", Attr: "purpose", NewValue: "new", At: 2000000000}}}
	m := New(src)
	updated, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	joined := strings.Join(m.cto.messages, "|")
	a, c, d := strings.Index(joined, "you:"), strings.Index(joined, "sent to"), strings.Index(joined, "cto:")
	if strings.Contains(joined, "charter") || !(a < c && c < d) {
		t.Fatalf("wrong order: %s", joined)
	}
}

func TestCTOPanePollingUpdatesStreamingMessage(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}, events: protocol.CTOEvents{Messages: []json.RawMessage{json.RawMessage(`{"id":"msg_1","type":"assistant","content":[{"type":"text","text":"par"}]}`)}, Next: 1}}
	m := New(src)
	updated, cmd := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	src.events.Messages[0] = json.RawMessage(`{"id":"msg_1","type":"assistant","content":[{"type":"text","text":"partial reply"}]}`)
	updated, cmd = m.update(tickMsg{})
	m = updated.(Model)
	if cmd == nil || !m.cto.polling {
		t.Fatal("tick did not poll CTO")
	}
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	if len(m.cto.messages) != 1 || !strings.Contains(m.cto.messages[0], "partial reply") {
		t.Fatalf("stream: %+v", m.cto.messages)
	}
}

func TestMapRefreshesWhenCTOPaneClosed(t *testing.T) {
	m := mapModel(120, 40, fakeGraph())
	m.mapOn = true
	m.mp.loading = false
	updated, cmd := m.update(tickMsg{})
	m = updated.(Model)
	if cmd == nil || !m.mp.loading {
		t.Fatal("open map did not refresh while CTO pane was closed")
	}
}

func TestCTOTitleShowsHarnessAndModel(t *testing.T) {
	m := Model{cto: &ctoState{harness: "claude", model: "opus"}}
	if got := testOutput(m.ctoView(80, 4)[0]); !strings.Contains(got, "CTO · claude · opus") {
		t.Fatalf("title: %s", got)
	}
}

// The CTO line names the model a Codex CTO runs on, so a switch never leaves
// the owner with an empty model (text frames at both sizes, B13).
func TestCTOTitleShowsTheCodexModel(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := Model{cto: &ctoState{harness: "codex", model: "gpt-fake"}}
		view := strings.Join(m.ctoView(size[0], size[1]), "\n")
		if got := ansi.Strip(view); !strings.Contains(got, "CTO · codex · gpt-fake") {
			t.Fatalf("%dx%d title: %s", size[0], size[1], got)
		}
		golden(t, fmt.Sprintf("cto_codex_model_%dx%d", size[0], size[1]), view)
	}
}

func TestCTOTitleUsesConfiguredModel(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}, events: protocol.CTOEvents{Model: "fake/m2"}}
	m := New(src)
	updated, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	m = updated.(Model)
	updated, _ = m.update(m.ctoPollCmd()())
	m = updated.(Model)
	if m.cto.configuredModel != "fake/m1" {
		t.Fatalf("saved model changed unexpectedly: %q", m.cto.configuredModel)
	}
	if got := testOutput(m.ctoView(80, 4)[0]); !strings.Contains(got, "CTO · opencode · fake/m1") {
		t.Fatalf("title does not show the configured model: %s", got)
	}
}

func TestCTOMessageShowsHarnessFailure(t *testing.T) {
	for _, raw := range []string{`{"type":"idle","outcome":"failed","error":{"type":"provider.upstream","message":"unknown model"}}`, `{"type":"assistant","error":{"name":"APIError","data":{"message":"no credentials"}}}`} {
		if got := ctoMessage(json.RawMessage(raw)); !strings.HasPrefix(got, "error: ") {
			t.Errorf("failure hidden: %s -> %q", raw, got)
		}
	}
}

func TestCTOEnterOnFocusedBoxRequestsPlan(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}}
	m := New(src)
	model, _ := m.startCTO()
	m = model.(Model)
	_, cmd := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter did not request a plan")
	}
	if _, ok := cmd().(enterMsg); !ok {
		t.Fatal("enter did not return an enter plan")
	}
}

func TestCTOEnterShowsOpeningAtOnce(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := ctoPart8Model(size[0], size[1], "Atlas")
		m.focus = focusCTO
		next, cmd := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if cmd == nil {
			t.Fatalf("%dx%d: enter did not ask for a plan", size[0], size[1])
		}
		m = next.(Model)
		view := m.testView()
		if plain := ansi.Strip(view); !strings.Contains(plain, "Opening the CTO") {
			t.Fatalf("%dx%d: no opening line in the CTO box:\n%s", size[0], size[1], plain)
		}
		golden(t, fmt.Sprintf("cto_opening_%dx%d", size[0], size[1]), view)
	}
}

func TestCTOEnterIgnoresASecondPressWhileOpening(t *testing.T) {
	t.Run("box", func(t *testing.T) {
		src := &fakeCTOSource{fakeSource: &fakeSource{snap: ctoSnapshot(), enterPlan: protocol.EnterPlan{Argv: []string{"fake-cto"}}}}
		m := ctoPart8Model(80, 24, "Atlas")
		m.src = src
		m.focus = focusCTO
		next, cmd := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if cmd == nil {
			t.Fatal("the first enter did not ask for a plan")
		}
		_ = cmd() // the daemon answers; the model has not seen the answer yet
		m = next.(Model)
		if !m.cto.opening || !strings.Contains(m.cto.enterNotice, "Opening the CTO") {
			t.Fatalf("the box does not show the open as in flight: %+v", m.cto)
		}
		_, second := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if second != nil {
			_ = second()
		}
		if len(src.enters) != 1 {
			t.Fatalf("a second enter during the open asked again: %+v", src.enters)
		}
	})
	t.Run("sessions row", func(t *testing.T) {
		src := &fakeCTOSource{fakeSource: &fakeSource{snap: ctoSnapshot(), enterPlan: protocol.EnterPlan{Argv: []string{"fake-cto"}}}}
		m := ctoPart8Model(80, 24, "Atlas")
		m.src = src
		m.activeOnly = false
		m.selected = ctoTestSession
		m.ensureSelection()
		next, cmd := m.startEnter()
		if cmd == nil {
			t.Fatal("the first enter did not ask for a plan")
		}
		_ = cmd()
		m = next
		if !m.cto.opening || !strings.Contains(m.cto.enterNotice, "Opening the CTO") {
			t.Fatalf("the row does not show the open as in flight: %+v", m.cto)
		}
		_, second := m.startEnter()
		if second != nil {
			_ = second()
		}
		if len(src.enters) != 1 {
			t.Fatalf("a second enter during the open asked again: %+v", src.enters)
		}
	})
}

func TestCTOEnterFailureShowsTheReason(t *testing.T) {
	m := ctoPart8Model(120, 34, "Atlas")
	m.focus = focusCTO
	next, _ := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	m, _ = m.onEnter(enterMsg{name: "CTO", cto: true, err: errors.New("startup failed: permission denied")})
	if m.cto.opening {
		t.Fatal("the open is still marked as in flight")
	}
	view := ansi.Strip(m.testView())
	if !strings.Contains(view, "startup failed: permission denied") {
		t.Fatalf("missing failure reason in the CTO box:\n%s", view)
	}
	if strings.Contains(view, "Opening the CTO") {
		t.Fatalf("the opening line stayed after the failure:\n%s", view)
	}
}

func TestCTOEnterTimeoutShowsTheReason(t *testing.T) {
	m := ctoPart8Model(120, 34, "Atlas")
	m.cto.opening = true
	m.cto.enterNotice = "Opening the CTO…"
	m, _ = m.onEnter(enterMsg{name: "CTO", cto: true, err: context.DeadlineExceeded})
	if m.cto.opening {
		t.Fatal("the open is still marked as in flight")
	}
	view := ansi.Strip(m.testView())
	if !strings.Contains(view, "timed out") || !strings.Contains(view, "context deadline exceeded") {
		t.Fatalf("missing timeout reason in the CTO box:\n%s", view)
	}
}

func TestCTOBoxHasNoInput(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}}
	m := New(src)
	model, _ := m.startCTO()
	m = model.(Model)
	m.cto.messages = []string{"cto: hello"}
	for _, key := range []string{"hello", "x", "a"} {
		next, cmd := m.ctoKey(tea.KeyPressMsg{Text: key, Code: []rune(key)[0]})
		if cmd != nil {
			t.Fatalf("%q started a command", key)
		}
		m = next.(Model)
	}
	if len(src.sent) != 0 || len(m.cto.messages) != 1 || m.cto.messages[0] != "cto: hello" {
		t.Fatalf("typing changed the box: sent=%v messages=%v", src.sent, m.cto.messages)
	}
}

func TestCTOBoxOKeyDoesNothing(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}}
	m := New(src)
	model, _ := m.startCTO()
	m = model.(Model)
	m.focus = focusCTO
	next, cmd := m.ctoKey(tea.KeyPressMsg{Text: string('o'), Code: 'o'})
	if cmd != nil {
		t.Fatal("o still opened the full CTO")
	}
	if next.(Model).focus != focusCTO {
		t.Fatal("o changed the focus")
	}
}

func TestCTOBoxHintAndHelp(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	model, _ := m.startCTO()
	m = model.(Model)
	m.focus = focusCTO
	view := ansi.Strip(strings.Join(m.ctoView(80, 8), "\n"))
	if !strings.Contains(view, "enter: open the CTO · ctrl+]: back") {
		t.Fatalf("box hint missing:\n%s", view)
	}
	line := ansi.Strip(m.helpLine(100))
	for _, want := range []string{"enter", "open CTO", "ctrl+]", "back"} {
		if !strings.Contains(line, want) {
			t.Errorf("key line missing %q: %s", want, line)
		}
	}
	for _, old := range []string{"send", "full screen"} {
		if strings.Contains(line, old) {
			t.Errorf("key line still says %q: %s", old, line)
		}
	}
	help := strings.Join(strings.Fields(ansi.Strip(strings.Join(m.helpContent(100), "\n"))), " ")
	if !strings.Contains(help, "enter opens the full CTO") {
		t.Fatalf("help does not describe Enter: %s", help)
	}
}

func TestCTOModelFormSaveAndCancel(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}}
	m := keys(New(src), "C", "m")
	if m.cto.settingsForm == nil {
		t.Fatal("model form did not open")
	}
	m = send(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	m = send(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m = send(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m.cto.settingsForm.input.SetValue("opus")
	next, cmd := m.update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("save did not start")
	}
	next, _ = m.update(cmd())
	m = next.(Model)
	if src.saved.Harness == nil || *src.saved.Harness != "claude" || src.saved.Model == nil || *src.saved.Model != "opus" || !strings.Contains(m.testView(), "CTO · claude · opus") {
		t.Fatalf("save: %+v view %s", src.saved, m.testView())
	}
	m = keys(m, "m")
	m = send(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.cto.settingsForm != nil || m.focus != focusCTO {
		t.Fatal("cancel failed")
	}
}

func TestCTOModelFormSwapsPerHarnessModelsAndSuggestions(t *testing.T) {
	snap := fakeSnapshot()
	for i := range snap.Nodes {
		if snap.Nodes[i].NodeID != snap.NodeID {
			continue
		}
		for j := range snap.Nodes[i].Harnesses {
			switch snap.Nodes[i].Harnesses[j].Name {
			case "opencode":
				snap.Nodes[i].Harnesses[j].Models = []string{"openai/gpt-6"}
			case "claude":
				snap.Nodes[i].Harnesses[j].Models = []string{"claude-sonnet-5-5", "claude-haiku-4-5"}
			}
		}
	}
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: snap}, settings: protocol.CTOSettings{
		Model: "openai/gpt-6", Harness: "opencode", OpenCodeModel: "openai/gpt-6", ClaudeModel: "haiku",
	}}
	m := New(src)
	m.snap = snap
	m = send(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = keys(m, "C")
	next, _ := m.update(m.ctoPollCmd()())
	m = next.(Model)
	m = keys(m, "m")
	if got := m.cto.settingsForm.input.Value(); got != "openai/gpt-6" {
		t.Fatalf("OpenCode model field = %q", got)
	}
	m = send(m, tea.KeyPressMsg{Code: tea.KeyRight})
	if got := m.cto.settingsForm.input.Value(); got != "haiku" {
		t.Fatalf("Claude model field = %q", got)
	}
	view := ansi.Strip(m.testView())
	for _, want := range []string{"Model:   haiku", "Suggestions: haiku, claude-haiku-4-5"} {
		if !strings.Contains(view, want) {
			t.Errorf("Claude form missing %q:\n%s", want, view)
		}
	}
	m = send(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	if got := m.cto.settingsForm.input.Value(); got != "openai/gpt-6" {
		t.Fatalf("OpenCode model was not restored: %q", got)
	}
	m = send(m, tea.KeyPressMsg{Code: tea.KeyRight})
	if got := m.cto.settingsForm.input.Value(); got != "haiku" {
		t.Fatalf("Claude model was not restored: %q", got)
	}
	m.cto.settingsForm.input.SetValue("")
	view = ansi.Strip(m.testView())
	for _, want := range []string{"Model:   default", "Suggestions: opus, sonnet, haiku, fable", "claude-sonnet-5-5"} {
		if !strings.Contains(view, want) {
			t.Errorf("Claude default form missing %q:\n%s", want, view)
		}
	}
	m.cto.settingsForm.input.SetValue("claude-sonnet")
	m = send(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = send(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = send(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.cto.settingsForm.input.Value(); got != "claude-sonnet-5-5" {
		t.Fatalf("Claude tab completion = %q", got)
	}
}

func TestCTOModelFormGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		snap := fakeSnapshot()
		for i := range snap.Nodes {
			if snap.Nodes[i].NodeID != snap.NodeID {
				continue
			}
			for j := range snap.Nodes[i].Harnesses {
				if snap.Nodes[i].Harnesses[j].Name == "claude" {
					snap.Nodes[i].Harnesses[j].Models = []string{"claude-sonnet-5-5"}
				}
			}
		}
		src := &fakeCTOSource{fakeSource: &fakeSource{snap: snap}}
		m := New(src)
		m.loc, m.now = time.UTC, func() time.Time { return t0 }
		m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = refresh(m, src.fakeSource)
		m.snap = snap
		m = quietFixtures(m)
		m.src = src
		m = send(m, m.ctoPollCmd()())
		m = keys(m, "C", "m")
		golden(t, fmt.Sprintf("cto_model_%dx%d", size[0], size[1]), m.testView())
		m = send(m, tea.KeyPressMsg{Code: tea.KeyRight})
		golden(t, fmt.Sprintf("cto_model_claude_default_%dx%d", size[0], size[1]), m.testView())
	}
}

func TestCTOProviderErrorsSuggestModelChange(t *testing.T) {
	for _, msg := range []string{"insufficient credits", "quota exceeded", "unknown model"} {
		got := ctoMessage(json.RawMessage(fmt.Sprintf(`{"type":"idle","error":{"message":%q}}`, msg)))
		if !strings.HasSuffix(got, " (m to change the model)") {
			t.Errorf("missing hint: %q", got)
		}
	}
	if got := ctoMessage(json.RawMessage(`{"error":{"message":"network unavailable"}}`)); strings.Contains(got, "m to change") {
		t.Fatal(got)
	}
}

func TestCTOWrapsLongLines(t *testing.T) {
	m := Model{cto: &ctoState{messages: []string{"cto: " + strings.Repeat("word ", 18)}, err: strings.Repeat("failure ", 16)}}
	view := m.ctoView(30, 12)
	joined := strings.Join(view, "\n")
	if !strings.Contains(joined, "  failure") {
		t.Fatalf("lines not wrapped:\n%s", joined)
	}
	for _, line := range view {
		if strings.Contains(line, "…") && !strings.Contains(line, "c: open the CTO") {
			t.Fatalf("line clipped: %q", line)
		}
		if ansi.StringWidth(line) > 30 {
			t.Fatalf("line too wide: %q", line)
		}
	}
	m.cto.messages = []string{strings.Repeat("x", 90), "newest"}
	m.cto.err = ""
	view = m.ctoView(30, 4)
	if !strings.Contains(strings.Join(view, "\n"), "newest") {
		t.Fatal("newest line hidden")
	}
}

func TestCTOLongErrorGolden(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = refresh(m, src.fakeSource)
	m = quietFixtures(m)
	m.src = src
	m = send(m, m.ctoPollCmd()())
	m = keys(m, "C")
	m.cto.err = "Provider request failed because the account has insufficient credits. Add credits or choose another model before retrying the request. The request was not completed."
	golden(t, "cto_long_error_80x24", m.testView())
}

func TestCTOMultilineReplyPreserved(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m.cto = &ctoState{generation: 1}
	m.applyCTOPoll(ctoPollMsg{generation: 1, events: protocol.CTOEvents{Messages: []json.RawMessage{json.RawMessage(`{"type":"assistant","text":"first\nsecond\n\nlast"}`)}}})
	if got := strings.Join(m.ctoView(40, 10), "\n"); !strings.Contains(got, "first") || !strings.Contains(got, "second") || strings.Contains(got, "first second") {
		t.Fatalf("lost line breaks: %s", got)
	}
}

func TestCTOMarkdownReply(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m.cto = &ctoState{messages: []string{"cto: **bold** and `code`\n\n| attr | draft |\n| --- | --- |\n| one | two |", "you: **plain**"}}
	got := ansi.Strip(strings.Join(m.ctoView(60, 15), "\n"))
	if strings.Contains(got, "**bold**") || strings.Contains(got, "`code`") || !strings.Contains(got, "bold") || !strings.Contains(got, "one") || !strings.Contains(got, "**plain**") {
		t.Fatalf("bad markdown rendering:\n%s", got)
	}
}

func TestCTOConversationScroll(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m.focus = focusCTO
	m.cto = &ctoState{messages: []string{"one", "two", "three", "four", "five", "six", "seven"}}
	view := func() string { return ansi.Strip(strings.Join(m.ctoView(40, 6), "\n")) }
	if got := view(); !strings.Contains(got, "seven") || !strings.Contains(got, "↑ more") {
		t.Fatalf("initial view: %s", got)
	}
	next, _ := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyPgUp})
	m = next.(Model)
	next, _ = m.ctoKey(tea.KeyPressMsg{Code: tea.KeyPgUp})
	m = next.(Model)
	if got := view(); strings.Contains(got, "seven") || !strings.Contains(got, "one") {
		t.Fatalf("scrolled view: %s", got)
	}
	next, _ = m.ctoKey(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	m = next.(Model)
	next, _ = m.ctoKey(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	m = next.(Model)
	if got := view(); !strings.Contains(got, "seven") {
		t.Fatalf("returned view: %s", got)
	}
}

func TestCTOMarkdownGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := New(&fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}})
		m.cto = &ctoState{messages: []string{"you: Please draft the charter.", "cto: Here is the **draft** with `scope`:\n\n| attr | draft |\n| --- | --- |\n| purpose | Build tools |\n| scope | The network |\n| owner | Team |\n| maturity | Early |\n| inputs | Requests |\n| outputs | Results |\n| dependencies | Gateway |\n| limits | No deploys |\n| review | Weekly |\n\nLet me know what you would change."}}
		m.focus = focusCTO
		view := strings.Join(m.ctoView(size[0], size[1]), "\n")
		golden(t, fmt.Sprintf("cto_markdown_%dx%d", size[0], size[1]), view)
	}
}

func TestCTOEnterEmptyPlanShowsError(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m, _ = m.onEnter(enterMsg{name: "CTO", cto: true})
	if !m.notice.err || !strings.Contains(m.notice.text, "Cannot enter the CTO") {
		t.Fatalf("empty CTO plan must show an error: %+v", m.notice)
	}
}

func TestCTOGroupsCharterActions(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m.cto = &ctoState{generation: 1}
	m.applyCTOPoll(ctoPollMsg{generation: 1, events: protocol.CTOEvents{Actions: []protocol.CTOAction{
		{Text: "charter cogforge: purpose updated · u to undo", At: 1},
		{Text: "charter cogforge: maturity updated · u to undo", At: 2},
	}}})
	if len(m.cto.messages) != 1 || m.cto.messages[0] != "charter cogforge: 2 fields updated · u to undo" {
		t.Fatalf("charter group: %v", m.cto.messages)
	}
}

func TestCTOMergedTimelineKeepsSwitchDivider(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m.cto = &ctoState{generation: 1}
	m.applyCTOPoll(ctoPollMsg{generation: 1, readSettings: true, harness: "claude", model: "opus", events: protocol.CTOEvents{
		Messages: []json.RawMessage{json.RawMessage(`{"type":"user","text":"old message","time":{"created":1000}}`), json.RawMessage(`{"type":"assistant","text":"new message","time":{"created":3000}}`)},
		Actions:  []protocol.CTOAction{{Text: "switched to claude · opus · 14:02", At: 2_000_000_000}},
	}})
	joined := strings.Join(m.cto.messages, "|")
	if !strings.Contains(joined, "old message") || !strings.Contains(joined, "switched to claude · opus · 14:02") || !strings.Contains(joined, "new message") {
		t.Fatal(joined)
	}
	m.applyCTOPoll(ctoPollMsg{generation: 1, readSettings: true, harness: "claude", model: "opus", events: protocol.CTOEvents{
		Messages: []json.RawMessage{json.RawMessage(`{"type":"user","text":"old message","time":{"created":1000}}`), json.RawMessage(`{"type":"assistant","text":"new message","time":{"created":3000}}`)},
		Actions:  []protocol.CTOAction{{Text: "switched to claude · opus · 14:02", At: 2_000_000_000}},
	}})
	if joined = strings.Join(m.cto.messages, "|"); strings.Count(joined, "old message") != 1 || strings.Count(joined, "new message") != 1 {
		t.Fatal(joined)
	}
}

func TestCTOSwitchDividerGolden(t *testing.T) {
	m := New(&fakeCTOSource{fakeSource: &fakeSource{}})
	m.cto = &ctoState{generation: 1}
	m.focus = focusCTO
	m.applyCTOPoll(ctoPollMsg{generation: 1, readSettings: true, harness: "claude", model: "opus", events: protocol.CTOEvents{
		Messages: []json.RawMessage{json.RawMessage(`{"type":"user","text":"OpenCode message","time":{"created":1793282700000}}`), json.RawMessage(`{"type":"assistant","text":"Claude reply","time":{"created":1793282820000}}`)},
		Actions:  []protocol.CTOAction{{Text: "switched to claude · opus · 14:07", At: 1793282760000000000}},
	}})
	golden(t, "cto_harness_switch_80x10", strings.Join(m.ctoView(80, 10), "\n"))
}

func TestCTOScrollLoadsOlderTimelinePage(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{}, pages: map[int]protocol.CTOEvents{
		-1: {Messages: []json.RawMessage{json.RawMessage(`{"type":"user","text":"older","time":{"created":1000}}`)}, Older: 0},
	}}
	m := New(src)
	m.cto = &ctoState{generation: 1}
	m.applyCTOPoll(ctoPollMsg{generation: 1, harness: "opencode", model: "fake/m1", events: protocol.CTOEvents{
		Messages: []json.RawMessage{json.RawMessage(`{"type":"user","text":"newer","time":{"created":2000}}`)}, Older: 1,
	}})
	m.cto.scrollMax = 0
	m.cto.pageRows = 1
	next, cmd := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if cmd == nil {
		t.Fatal("scrolling past the oldest loaded entry did not request a page")
	}
	m = next.(Model)
	page := cmd()
	next, _ = m.Update(page)
	m = next.(Model)
	joined := strings.Join(m.cto.messages, "|")
	if !strings.Contains(joined, "you: older") || !strings.Contains(joined, "you: newer") || m.cto.olderCursor != 0 {
		t.Fatalf("older page was not added: messages=%q cursor=%d", joined, m.cto.olderCursor)
	}
}

func TestCTOEnterShowsStartupResultsInBox(t *testing.T) {
	m := newModel(120, 24)
	m.cto = &ctoState{}
	m, _ = m.onEnter(enterMsg{name: "CTO", cto: true, err: errors.New("startup failed: permission denied")})
	if view := strings.Join(m.ctoView(120, 8), "\n"); !strings.Contains(view, "startup failed: permission denied") {
		t.Fatalf("missing startup error in CTO box: %s", view)
	}
	notice := "The CTO's Claude conversation was closed by Claude Code; started a new one."
	m, _ = m.onEnterDone(enterDoneMsg{name: "CTO", ctoNotice: notice})
	if view := strings.Join(m.ctoView(120, 8), "\n"); !strings.Contains(view, notice) {
		t.Fatalf("missing recovery notice in CTO box: %s", view)
	}
}

func TestCTOBoxShowsTheStartOfALongError(t *testing.T) {
	m := New(&fakeSource{snap: fakeSnapshot()})
	m.cto.err = "Provider request failed because the account has insufficient credits. Add credits or choose another model before retrying the request. The request was not completed."
	box := ansi.Strip(strings.Join(m.ctoView(76, 4), "\n"))
	if !strings.Contains(box, "error: Provider request failed") {
		t.Errorf("the box lost the start of the error:\n%s", box)
	}
	if !strings.Contains(box, "…") {
		t.Errorf("the clipped error has no ellipsis:\n%s", box)
	}
	if strings.Contains(box, "The request was not completed.") {
		t.Errorf("the box still shows only the tail of the error:\n%s", box)
	}
	// A box with room for the whole error shows all of it.
	tall := ansi.Strip(strings.Join(m.ctoView(76, 10), "\n"))
	if !strings.Contains(tall, "error: Provider request failed") || !strings.Contains(tall, "The request was not completed.") {
		t.Errorf("a roomy box did not show the whole error:\n%s", tall)
	}
}

func TestInitialCTOPollDoesNotShowNotRegistered(t *testing.T) {
	m := newModel(120, 34)
	m.cto = &ctoState{generation: 1}
	m.applyCTOPoll(ctoPollMsg{generation: 1, err: errors.New("the CTO session is not registered; start the CTO from the owner interface")})
	if m.cto.err != "" || strings.Contains(strings.Join(m.ctoView(120, 8), "\n"), "not registered") {
		t.Fatalf("initial dormant CTO poll showed an error: %q", m.cto.err)
	}
}

func TestCTOLocalCommandMarkupGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := New(&fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}})
		m.cto = &ctoState{messages: []string{
			"you: /mcp",
			"/mcp → Failed to reconnect to agent-net-cto: CONNECTION_CLOSED",
			"cto: Reconnecting to the network...",
		}}
		m.focus = focusCTO
		view := strings.Join(m.ctoView(size[0], size[1]), "\n")
		golden(t, fmt.Sprintf("cto_local_command_%dx%d", size[0], size[1]), view)
	}
}

func TestCTOLocalCommandParsing(t *testing.T) {
	raw1 := json.RawMessage(`{"type":"user","text":"<command-name>/mcp</command-name>\n  <command-message>mcp</command-message>\n  <command-args></command-args>"}`)
	text1, cmd1 := ctoMessageWithCmd(raw1, "")
	if text1 != "you: /mcp" || cmd1 != "/mcp" {
		t.Fatalf("turn 1: got text %q, cmd %q; want %q, %q", text1, cmd1, "you: /mcp", "/mcp")
	}

	rawArgs := json.RawMessage(`{"type":"user","text":"<command-name>/mcp</command-name>\n  <command-message>mcp</command-message>\n  <command-args>status</command-args>"}`)
	textArgs, _ := ctoMessageWithCmd(rawArgs, "")
	if textArgs != "you: /mcp status" {
		t.Fatalf("turn 1 with args: got text %q; want %q", textArgs, "you: /mcp status")
	}

	raw2 := json.RawMessage(`{"type":"user","text":"<local-command-stdout>Failed to reconnect to agent-net-cto: CONNECTION_CLOSED"}`)
	text2, _ := ctoMessageWithCmd(raw2, cmd1)
	want2 := "/mcp → Failed to reconnect to agent-net-cto: CONNECTION_CLOSED"
	if text2 != want2 {
		t.Fatalf("turn 2 stdout: got text %q; want %q", text2, want2)
	}

	rawErr := json.RawMessage(`{"type":"user","text":"<local-command-stderr>connection refused</local-command-stderr>"}`)
	textErr, _ := ctoMessageWithCmd(rawErr, cmd1)
	wantErr := "/mcp → connection refused"
	if textErr != wantErr {
		t.Fatalf("turn 2 stderr: got text %q; want %q", textErr, wantErr)
	}

	m := newModel(120, 34)
	m.cto = &ctoState{generation: 1}
	m.applyCTOPoll(ctoPollMsg{
		generation: 1,
		events: protocol.CTOEvents{
			Messages: []json.RawMessage{raw1, raw2},
		},
	})
	if len(m.cto.messages) != 2 || m.cto.messages[0] != "you: /mcp" || m.cto.messages[1] != want2 {
		t.Fatalf("cto.messages: got %v, want [%q, %q]", m.cto.messages, "you: /mcp", want2)
	}
}

// ctoFormSnapshot is a snapshot whose own machine has the given harnesses, each
// with its models.
func ctoFormSnapshot(harnesses map[string][]string) Snapshot {
	snap := fakeSnapshot()
	for i := range snap.Nodes {
		if snap.Nodes[i].NodeID != snap.NodeID {
			continue
		}
		snap.Nodes[i].Harnesses = nil
		for _, name := range []string{"claude", "opencode", "pi", "codex"} {
			if models, ok := harnesses[name]; ok {
				snap.Nodes[i].Harnesses = append(snap.Nodes[i].Harnesses, protocol.HarnessInfo{Name: name, Models: models})
			}
		}
	}
	return snap
}

// The form lists the harnesses the CTO can run on that this machine has, Pi
// never, and keeps each harness's own model while the owner moves between them.
func TestCTOModelFormListsUsableHarnesses(t *testing.T) {
	snap := ctoFormSnapshot(map[string][]string{"claude": nil, "opencode": {"openai/gpt-6"}, "pi": {"x"}, "codex": {"gpt-6.1-codex"}})
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: snap}, settings: protocol.CTOSettings{
		Model: "openai/gpt-6", Harness: "opencode", OpenCodeModel: "openai/gpt-6", ClaudeModel: "haiku", CodexModel: "gpt-6.1-codex:high",
	}}
	m := New(src)
	m.snap = snap
	m = send(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = keys(m, "C")
	m = send(m, m.ctoPollCmd()())
	m = keys(m, "m")
	if got := strings.Join(m.cto.settingsForm.harnesses, ","); got != "claude,opencode,codex" {
		t.Fatalf("harnesses %s", got)
	}
	m = send(m, tea.KeyPressMsg{Code: tea.KeyRight})
	if f := m.cto.settingsForm; f.harness != "codex" || f.input.Value() != "gpt-6.1-codex:high" {
		t.Fatalf("codex: %s %q", f.harness, f.input.Value())
	}
	if view := ansi.Strip(m.testView()); !strings.Contains(view, "Harness: claude  opencode  [codex]") {
		t.Errorf("codex form:\n%s", view)
	}
	draft := m.cto.settingsForm.input.Value()
	m.cto.settingsForm.input.SetValue("")
	if view := ansi.Strip(m.testView()); !strings.Contains(view, "Suggestions: gpt-6.1-codex") {
		t.Errorf("codex suggestions:\n%s", view)
	}
	m.cto.settingsForm.input.SetValue(draft)
	m = send(m, tea.KeyPressMsg{Code: tea.KeyRight})
	if f := m.cto.settingsForm; f.harness != "claude" || f.input.Value() != "haiku" {
		t.Fatalf("wrap to claude: %s %q", f.harness, f.input.Value())
	}
	m = send(m, tea.KeyPressMsg{Code: tea.KeyLeft})
	next, cmd := m.update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("save did not start")
	}
	m = next.(Model)
	m = send(m, cmd())
	if src.saved.Harness == nil || *src.saved.Harness != "codex" || *src.saved.Model != "gpt-6.1-codex:high" {
		t.Fatalf("saved %+v", src.saved)
	}

	// A machine without Codex does not offer it.
	snap = ctoFormSnapshot(map[string][]string{"claude": nil, "opencode": nil})
	src = &fakeCTOSource{fakeSource: &fakeSource{snap: snap}, settings: protocol.CTOSettings{Harness: "opencode"}}
	m = New(src)
	m.snap = snap
	m = keys(m, "C")
	m = send(m, m.ctoPollCmd()())
	m = keys(m, "m")
	if got := strings.Join(m.cto.settingsForm.harnesses, ","); got != "claude,opencode" {
		t.Fatalf("harnesses without codex %s", got)
	}
}

// Text frames of the form on Codex, at both sizes (B13).
func TestCTOModelFormCodexGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		snap := ctoFormSnapshot(map[string][]string{"claude": nil, "opencode": {"openai/gpt-6"}, "codex": {"gpt-6.1-codex", "gpt-6.1-codex-mini"}})
		src := &fakeCTOSource{fakeSource: &fakeSource{snap: snap}, settings: protocol.CTOSettings{
			Model: "openai/gpt-6", Harness: "opencode", OpenCodeModel: "openai/gpt-6", CodexModel: "gpt-6.1-codex:high",
		}}
		m := New(src)
		m.loc, m.now = time.UTC, func() time.Time { return t0 }
		m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = refresh(m, src.fakeSource)
		m.snap = snap
		m = quietFixtures(m)
		m.src = src
		m = send(m, m.ctoPollCmd()())
		m = keys(m, "C", "m")
		m = send(m, tea.KeyPressMsg{Code: tea.KeyRight})
		golden(t, fmt.Sprintf("cto_model_codex_%dx%d", size[0], size[1]), m.testView())
	}
}

func TestCTOHarnessSwitchIgnoresPaste(t *testing.T) {
	m := newModel(80, 24)
	m.focus = focusCTO
	title, model := newTextInput(), newTextInput()
	title.SetValue("title")
	model.SetValue("model")
	m.cto.settingsForm = &ctoSettingsForm{harness: "claude", titleInput: title, input: model, field: 0}
	next, _ := m.Update(tea.PasteMsg{Content: "q x"})
	m = next.(Model)
	f := m.cto.settingsForm
	if f == nil || f.field != 0 || f.harness != "claude" || f.titleInput.Value() != "title" || f.input.Value() != "model" || m.quitting {
		t.Fatal("paste changed the harness switch or another field")
	}
}
