package daemon

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's answer in Claude Code's question box (AskUserQuestion) fires no
// prompt hook. It is only in the transcript, as the result of the tool call.
// These tests write that pair by hand, in the shape Claude Code 2.1 writes it.

const deleteQuestion = "Should I delete the old replay branch today?"

// claudeSession adds a Claude session of this machine to the rig.
func (r *queuedRig) claudeSession(native, sid string) {
	r.d.sessions[key("claude", native)] = &localSession{info: protocol.SessionInfo{Harness: "claude", NativeID: native, Cwd: "/code", Status: "busy"}, sessionID: sid}
}

// asked writes the assistant entry of a question box. extra joins the tool
// input, which is what the agent sent.
func (r *queuedRig) asked(t *testing.T, native, id string, extra map[string]any) {
	t.Helper()
	input := map[string]any{"questions": []any{map[string]any{"question": deleteQuestion, "header": "Cleanup",
		"options": []any{map[string]any{"label": "Yes, delete it"}, map[string]any{"label": "No, keep it"}}}}}
	for k, v := range extra {
		input[k] = v
	}
	r.entry(t, native, map[string]any{"type": "assistant", "isSidechain": false, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "AskUserQuestion", "input": input}}}})
}

// answered writes the user entry with the result of the question box.
func (r *queuedRig) answered(t *testing.T, native, id string, result map[string]any) {
	t.Helper()
	r.entry(t, native, map[string]any{"type": "user", "isSidechain": false, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id,
			"content": `The user answered: "` + deleteQuestion + `"="answer".`}}},
		"toolUseResult": result})
}

func TestQuestionBoxAnswerCountsForAnotherSession(t *testing.T) {
	r := newQueuedRig(t)
	r.claudeSession("c1", "s_c1")
	r.asked(t, "c1", "toolu_1", nil)
	// A quote check reads the question before the owner has answered it.
	refuseOwnerWords(t, r.d, "s_other", "Yes, delete it")
	r.answered(t, "c1", "toolu_1", map[string]any{
		"answers":     map[string]any{deleteQuestion: "Yes, delete it"},
		"annotations": map[string]any{deleteQuestion: map[string]any{"notes": "keep the tag though", "preview": "rm -rf everything"}},
		"response":    "and prune the remote too",
	})
	for _, quote := range []string{"Yes, delete it", "keep the tag though", "prune the remote too"} {
		if src, ok, err := r.d.checkOwnerWords(t.Context(), "s_other", quote); err != nil || !ok || src.session != "s_c1" {
			t.Fatalf("the answer %q does not count: %+v %v %v", quote, src, ok, err)
		}
	}
}

// The agent wrote the question. Words it put there are not the owner's, also
// after he answered No.
func TestQuestionBoxQuestionTextIsNotTheOwnersWords(t *testing.T) {
	r := newQueuedRig(t)
	r.claudeSession("c1", "s_c1")
	r.asked(t, "c1", "toolu_1", nil)
	r.answered(t, "c1", "toolu_1", map[string]any{"answers": map[string]any{deleteQuestion: "No, keep it"}})
	if !r.d.ownerWordsMatch("s_c1", "No, keep it") {
		t.Fatal("the answer was not kept")
	}
	if r.d.ownerWordsMatch("s_c1", "delete the old replay branch") {
		t.Fatal("the question text counted as the owner's words")
	}
}

// An option's label is the agent's text. Picking it counts for the whole label
// only, never for words inside it.
func TestQuestionBoxPickedLabelCountsOnlyWhole(t *testing.T) {
	r := newQueuedRig(t)
	r.claudeSession("c1", "s_c1")
	r.asked(t, "c1", "toolu_1", askedOptions(false, "No, do not delete the branch", "Yes, delete the branch"))
	r.answered(t, "c1", "toolu_1", map[string]any{"answers": map[string]any{deleteQuestion: "No, do not delete the branch"}})
	refuseOwnerWords(t, r.d, "s_other", "delete the branch")
	wantRigWords(t, r, "no, do not  delete the branch")
}

// With several picks, the answer is one comma-separated line. Each label in it
// counts whole only, and what he typed himself still counts in part.
func TestQuestionBoxSeveralPickedLabelsCountOnlyWhole(t *testing.T) {
	r := newQueuedRig(t)
	r.claudeSession("c1", "s_c1")
	r.asked(t, "c1", "toolu_1", askedOptions(true, "Yes, delete the branch", "Prune the remote", "Drop the tag"))
	r.answered(t, "c1", "toolu_1", map[string]any{"answers": map[string]any{deleteQuestion: "Yes, delete the branch, Prune the remote, after the release ships"}})
	for _, quote := range []string{"delete the branch", "the branch, Prune"} {
		refuseOwnerWords(t, r.d, "s_other", quote)
	}
	for _, quote := range []string{"Yes, delete the branch", "Prune the remote", "the release ships"} {
		wantRigWords(t, r, quote)
	}
}

// askedOptions is the tool input of a box with these option labels.
func askedOptions(multi bool, labels ...string) map[string]any {
	options := []any{}
	for _, label := range labels {
		options = append(options, map[string]any{"label": label})
	}
	return map[string]any{"questions": []any{map[string]any{"question": deleteQuestion, "header": "Cleanup", "multiSelect": multi, "options": options}}}
}

func wantRigWords(t *testing.T, r *queuedRig, quote string) {
	t.Helper()
	if src, ok, err := r.d.checkOwnerWords(t.Context(), "s_other", quote); err != nil || !ok || src.session != "s_c1" {
		t.Fatalf("%q does not count: %+v %v %v", quote, src, ok, err)
	}
}

// Only a box a person answered gives words.
func TestQuestionBoxWithoutAPersonGivesNoWords(t *testing.T) {
	r := newQueuedRig(t)
	r.claudeSession("c1", "s_c1")
	answers := func(text string) map[string]any {
		return map[string]any{"answers": map[string]any{deleteQuestion: text}}
	}
	// Claude Code closed the box after idle time.
	r.asked(t, "c1", "toolu_1", nil)
	timedOut := answers("delete it after idle")
	timedOut["afkTimeoutMs"] = 60000
	r.answered(t, "c1", "toolu_1", timedOut)
	// The agent filled the answer in itself.
	r.asked(t, "c1", "toolu_2", answers("delete it prefilled"))
	r.answered(t, "c1", "toolu_2", answers("delete it prefilled"))
	// Another tool returned something shaped like answers.
	r.answered(t, "c1", "toolu_3", answers("delete it from a tool"))
	for _, quote := range []string{"delete it after idle", "delete it prefilled", "delete it from a tool"} {
		if r.d.ownerWordsMatch("s_c1", quote) {
			t.Fatalf("%q counted as the owner's words", quote)
		}
	}
}

func TestWorkerTranscriptGivesNoOwnerWords(t *testing.T) {
	r := newQueuedRig(t)
	r.claudeSession("c1", "s_c1")
	r.d.workers = map[string]*worker{"w_1": {sessionID: "s_c1"}}
	r.queued(t, "c1", time.Now(), map[string]any{"prompt": "merge the replay change", "commandMode": "prompt", "origin": map[string]any{"kind": "human"}})
	r.asked(t, "c1", "toolu_1", nil)
	r.answered(t, "c1", "toolu_1", map[string]any{"answers": map[string]any{deleteQuestion: "Yes, delete it"}})
	for _, quote := range []string{"merge the replay change", "Yes, delete it"} {
		if r.d.ownerWordsMatch("s_c1", quote) {
			t.Fatalf("a worker's %q counted as the owner's words", quote)
		}
	}
}
