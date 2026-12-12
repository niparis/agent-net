package daemon

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's answer in Claude Code's question box (AskUserQuestion) is his
// words too. It fires no prompt hook: it is only in the transcript, as the
// result of the tool call.

var (
	askName       = []byte(`"AskUserQuestion"`)
	askResultMark = []byte(`"answers"`)
)

// questionAnswer is one text the owner gave in a question box. exact is set for
// a label he picked: the agent wrote those words.
type questionAnswer struct {
	text  string
	exact bool
	at    time.Time
}

// askedQuestion is what a box offered for one question.
type askedQuestion struct {
	Question    string `json:"question"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label string `json:"label"`
	} `json:"options"`
}

// commaParts is one form for a label and a part of an answer to compare in.
func commaParts(parts []string) string {
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return protocol.NormalizeOwnerWords(strings.Join(parts, ", "))
}

// split sorts one answer into the labels he picked and what he typed himself.
// Several picks come as one comma-separated line, and a label may hold commas.
// An answer to a question the box did not list counts as picked, so only whole.
func (q *askedQuestion) split(answer string) (picked, typed []string) {
	if q == nil {
		return []string{answer}, nil
	}
	labels := map[string]bool{}
	// longest is the most parts a label has: no longer span can be one.
	longest := 0
	for _, o := range q.Options {
		label := strings.Split(o.Label, ",")
		longest = max(longest, len(label))
		labels[commaParts(label)] = true
	}
	if labels[commaParts(strings.Split(answer, ","))] {
		return []string{answer}, nil
	}
	if !q.MultiSelect {
		return nil, []string{answer}
	}
	parts := strings.Split(answer, ",")
	// own is where the run of text he typed starts.
	own := 0
	flush := func(end int) {
		if end > own {
			typed = append(typed, strings.TrimSpace(strings.Join(parts[own:end], ",")))
		}
	}
	for i := 0; i < len(parts); i++ {
		for j := min(len(parts), i+longest); j > i; j-- {
			if !labels[commaParts(slices.Clone(parts[i:j]))] {
				continue
			}
			flush(i)
			picked = append(picked, strings.TrimSpace(strings.Join(parts[i:j], ",")))
			own, i = j, j-1
			break
		}
	}
	flush(len(parts))
	return picked, typed
}

// questionAnswers reads one transcript line. It notes a question box call, and
// for the result of one returns what the owner gave: the labels he picked, the
// text he typed as an answer, his notes, and what he typed instead of an
// option. The questions, option descriptions and previews are the agent's text
// and are never returned.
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
	var asked []askedQuestion
	answered := false
	for _, b := range blocks {
		switch {
		case e.Type == "assistant" && b.Type == "tool_use" && b.Name == "AskUserQuestion":
			// An agent can send answers with its question. A box like that
			// gives no words.
			if b.Input["answers"] != nil || b.Input["annotations"] != nil || b.Input["response"] != nil {
				continue
			}
			var questions []askedQuestion
			if json.Unmarshal(b.Input["questions"], &questions) != nil {
				questions = nil
			}
			if p.asked == nil {
				p.asked = map[string][]askedQuestion{}
			}
			p.asked[b.ID] = questions
		case e.Type == "user" && b.Type == "tool_result":
			questions, ok := p.asked[b.ToolUseID]
			if !ok {
				continue
			}
			delete(p.asked, b.ToolUseID)
			if !b.IsError {
				asked, answered = append(asked, questions...), true
			}
		}
	}
	if !answered {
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
	var out []questionAnswer
	add := func(exact bool, texts ...string) {
		for _, text := range texts {
			if text != "" {
				out = append(out, questionAnswer{text: text, exact: exact, at: at})
			}
		}
	}
	for question, answer := range r.Answers {
		var q *askedQuestion
		if i := slices.IndexFunc(asked, func(a askedQuestion) bool { return a.Question == question }); i >= 0 {
			q = &asked[i]
		}
		picked, typed := q.split(answer)
		add(true, picked...)
		add(false, typed...)
	}
	add(false, r.Response)
	for _, a := range r.Annotations {
		add(false, a.Notes)
	}
	return out
}
