package daemon

import (
	"bytes"
	"encoding/json"
	"slices"
	"time"
)

// The owner's answer in Claude Code's question box (AskUserQuestion) is his
// words too. It fires no prompt hook: it is only in the transcript, as the
// result of the tool call.

var (
	askName       = []byte(`"AskUserQuestion"`)
	askResultMark = []byte(`"answers"`)
)

// questionAnswer is one text the owner gave in a question box.
type questionAnswer struct {
	text string
	at   time.Time
}

// questionAnswers reads one transcript line. It notes a question box call, and
// for the result of one returns what the owner gave: the option or text of each
// answer, his notes, and what he typed instead of an option. The questions,
// option descriptions and previews are the agent's text and are never returned.
// The caller holds sweepMu.
func (p *ownerPrompts) questionAnswers(line []byte) []questionAnswer {
	call := bytes.Contains(line, askName)
	if !call && (len(p.asked) == 0 || !bytes.Contains(line, askResultMark)) {
		return nil
	}
	var e struct {
		Type      string `json:"type"`
		Sidechain bool   `json:"isSidechain"`
		Timestamp string `json:"timestamp"`
		Message   struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Result json.RawMessage `json:"toolUseResult"`
	}
	if json.Unmarshal(line, &e) != nil || e.Sidechain {
		return nil
	}
	var blocks []struct {
		Type      string                     `json:"type"`
		ID        string                     `json:"id"`
		Name      string                     `json:"name"`
		Input     map[string]json.RawMessage `json:"input"`
		ToolUseID string                     `json:"tool_use_id"`
		IsError   bool                       `json:"is_error"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return nil
	}
	asked := false
	for _, b := range blocks {
		switch {
		case e.Type == "assistant" && b.Type == "tool_use" && b.Name == "AskUserQuestion":
			// An agent can send answers with its question. A box like that
			// gives no words.
			if b.Input["answers"] != nil || b.Input["annotations"] != nil || b.Input["response"] != nil {
				continue
			}
			if p.asked == nil {
				p.asked = map[string]bool{}
			}
			p.asked[b.ID] = true
		case e.Type == "user" && b.Type == "tool_result" && p.asked[b.ToolUseID]:
			delete(p.asked, b.ToolUseID)
			asked = asked || !b.IsError
		}
	}
	if !asked {
		return nil
	}
	var r struct {
		Answers     map[string]string `json:"answers"`
		Annotations map[string]struct {
			Notes string `json:"notes"`
		} `json:"annotations"`
		Response string `json:"response"`
		// Set when Claude Code closed the box because nobody was there.
		AfkTimeoutMs float64 `json:"afkTimeoutMs"`
	}
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil || json.Unmarshal(e.Result, &r) != nil || r.AfkTimeoutMs > 0 {
		return nil
	}
	texts := []string{r.Response}
	for _, answer := range r.Answers {
		texts = append(texts, answer)
	}
	for _, a := range r.Annotations {
		texts = append(texts, a.Notes)
	}
	slices.Sort(texts)
	var out []questionAnswer
	for _, text := range slices.Compact(texts) {
		if text != "" {
			out = append(out, questionAnswer{text: text, at: at})
		}
	}
	return out
}
