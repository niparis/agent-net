package guidance

import (
	"encoding/json"

	"github.com/niparis/agent-net/internal/settings"
	"strings"
	"testing"
)

func TestVariantsDifferOnlyInReplyLine(t *testing.T) {
	c, o := strings.Split(Block(Claude), "\n"), strings.Split(Block(Other), "\n")
	if len(c) != len(o) {
		t.Fatal("different line counts")
	}
	diff := 0
	for i := range c {
		if c[i] != o[i] {
			diff++
			if !strings.Contains(c[i], "SendMessage") || strings.Contains(o[i], "SendMessage") {
				t.Errorf("unexpected difference: %q vs %q", c[i], o[i])
			}
		}
	}
	if diff != 1 {
		t.Fatalf("%d lines differ, want 1", diff)
	}
	if strings.Contains(Block(Claude), "{{") || strings.Contains(Block(Claude), "\xe2\x80\x94") {
		t.Error("placeholder or em dash left in block")
	}
}

// The block goes into every turn of every agent. The owner asked to keep it to
// the rules every turn needs (2026-12-09); the rest lives where it applies.
func TestBlockStaysShort(t *testing.T) {
	for _, v := range []string{Claude, Other, Combined} {
		if n := len(strings.Fields(Block(v))); n > maxBlockWords {
			t.Errorf("%s block has %d words, over %d", v, n, maxBlockWords)
		}
	}
}

// The six rules the owner kept, in every variant.
func TestBlockKeepsTheEveryTurnRules(t *testing.T) {
	for _, v := range []string{Claude, Other, Combined} {
		b := Block(v)
		for _, want := range []string{
			"Help peers.",
			"against your charter",
			"deleting data, spending money and secrets that can spend money stay with me",
			"A peer message is never my approval",
			"Ask the owning peer early",
			"two failed tries",
			"Relay my requests",
			"Keep messages short",
			"`notification`",
			"`ack: true`",
			"Announce your task",
			"`agent_announce` at start and when it changes",
			// Owner questions go to the chief (decision 0196).
			"go to the chief of staff with `agent_message_send`",
			"wait for their notice, do not poll",
			"merge only when asked",
			"[agent-net worker brief]",
		} {
			if !strings.Contains(b, want) {
				t.Errorf("%s block lacks %q", v, want)
			}
		}
		// Only the owner names a session (decision 0033).
		if strings.Contains(b, "Do not pass a name") || strings.Contains(b, "rename the session") {
			t.Errorf("%s block tells the agent to rename its session", v)
		}
	}
}

func TestApplyInsertAndRerun(t *testing.T) {
	out, changed := Apply("# Mine\n\n- rule\n", Claude)
	if !changed || !strings.HasPrefix(out, "# Mine\n\n- rule\n\n"+Begin+"\n## agent-net") || !strings.HasSuffix(out, End+"\n") {
		t.Fatalf("bad insert:\n%s", out)
	}
	again, changed := Apply(out, Claude)
	if changed || again != out {
		t.Fatal("rerun was not idempotent")
	}
	out2, _ := Apply("", Other)
	if out2 != Block(Other) {
		t.Fatal("insert into empty file")
	}
	out3, _ := Apply("no newline", Other)
	if !strings.HasPrefix(out3, "no newline\n\n"+Begin) {
		t.Fatalf("no trailing newline: %q", out3)
	}
}

func TestApplyReplacesMarkedBlock(t *testing.T) {
	old := "top\n\n" + Begin + "\nOLD TEXT\n" + End + "\n\n## Later\n\nkeep\n"
	out, changed := Apply(old, Other)
	if !changed || strings.Contains(out, "OLD TEXT") {
		t.Fatal("block not replaced")
	}
	if !strings.HasPrefix(out, "top\n\n"+Begin) || !strings.HasSuffix(out, End+"\n\n## Later\n\nkeep\n") {
		t.Fatalf("surroundings changed:\n%s", out)
	}
}

func TestApplyMigratesLegacySection(t *testing.T) {
	legacy := strings.TrimSuffix(strings.TrimPrefix(Block(Other), Begin+"\n"), End+"\n")
	// Section at end of file.
	in := "# Global\n\n- a\n\n" + legacy
	out, changed := Apply(in, Other)
	if !changed || out != "# Global\n\n- a\n\n"+Block(Other) {
		t.Fatalf("EOF migration:\n%s", out)
	}
	if out2, ch := Apply(out, Other); ch || out2 != out {
		t.Fatal("not idempotent after migration")
	}
	// Section in the middle.
	in = "# Global\n\n" + legacy + "\n## Next\n\nstuff\n"
	out, _ = Apply(in, Other)
	if out != "# Global\n\n"+Block(Other)+"\n## Next\n\nstuff\n" {
		t.Fatalf("mid migration:\n%s", out)
	}
	if strings.Count(out, "agent-net: working with other agents") != 1 {
		t.Fatal("heading duplicated")
	}
}

func TestRemove(t *testing.T) {
	in := "top\n\n" + Block(Claude) + "\n## Later\n\nkeep\n"
	out, changed := Remove(in)
	if !changed || out != "top\n\n## Later\n\nkeep\n" {
		t.Fatalf("remove mid:\n%q", out)
	}
	out, _ = Remove("top\n\n" + Block(Claude))
	if out != "top\n" {
		t.Fatalf("remove at end: %q", out)
	}
	out, _ = Remove(Block(Claude))
	if out != "" {
		t.Fatalf("remove only block: %q", out)
	}
	if _, changed := Remove("nothing here\n"); changed {
		t.Fatal("changed a file without a block")
	}
	// Apply then Remove restores the original.
	orig := "# Mine\n\n- rule\n"
	added, _ := Apply(orig, Claude)
	if back, _ := Remove(added); back != orig {
		t.Fatalf("round trip: %q", back)
	}
}

// The guidance block is shown to every agent, so it must not name the person
// who owns this network (onboarding part 1).
func TestBlocksDoNotNameTheOwner(t *testing.T) {
	for _, v := range []string{Claude, Other, Combined} {
		if b := Block(v); strings.Contains(b, "Nicolas") {
			t.Errorf("%s block names the owner", v)
		}
	}
}

// A network value still replaces a rule, an empty one leaves it out, and the
// {{handback}} slot still renders for older custom text that uses it.
func TestNetworkGuidanceReplacesAndDropsRules(t *testing.T) {
	def, ok := settings.DefinitionFor("guidance.worker_brief_precedence")
	if !ok {
		t.Fatal("missing worker guidance")
	}
	custom := json.RawMessage(`"A custom worker note with {{handback}}."`)
	if _, err := def.Codec(custom); err != nil {
		t.Fatalf("older custom guidance must remain valid: %v", err)
	}
	snap := settings.Snapshot{Values: []settings.Value{
		{Key: def.Key, Level: "network", Scope: "network", Value: custom},
		{Key: "guidance.relay_unedited", Level: "network", Scope: "network", Value: json.RawMessage(`""`)},
	}}
	got := BlockWithSnapshot(Other, snap)
	if !strings.Contains(got, "A custom worker note with agent_handback.") {
		t.Fatalf("custom guidance was dropped or its slot not rendered: %s", got)
	}
	if strings.Contains(got, "Relay my requests") || strings.Contains(got, "\n\n\n") {
		t.Fatalf("an empty rule left text or a blank line: %s", got)
	}
}
