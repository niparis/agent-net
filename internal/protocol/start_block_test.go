package protocol

import "testing"

func TestStripStartBlock(t *testing.T) {
	charter := AgentCharterHeading + "\npurpose: run the network\nrules: plain English"
	notes := NotesIndexHeading + "1): deploy-order. Read one with agent_notes_find; save one with agent_note_write."
	orders := StandingOrdersBrief([]StandingOrder{{ID: "o1", Text: "reply in French"}, {ID: "o2", Text: "keep workers small"}})
	handover := HandoverPointer("handover-2026-12-12")
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"charter and notes", charter + "\n" + notes + "\n\nplease check the release", "please check the release"},
		{"charter only", charter + "\n\nplease check the release", "please check the release"},
		{"charter, notes, standing orders and handover", charter + "\n" + notes + "\n" + orders + "\n" + handover + "\n\nplease check the release", "please check the release"},
		{"charter, standing orders and handover", charter + "\n" + orders + "\n" + handover + "\n\nplease check the release", "please check the release"},
		{"standing orders and handover without a charter", orders + "\n" + handover + "\n\nplease check the release", "please check the release"},
		{"blank line in a charter with standing orders", AgentCharterHeading + "\nrules: one\n\ntwo\n" + orders + "\n" + handover + "\n\nplease check the release", "please check the release"},
		{"blank line in a charter value", AgentCharterHeading + "\nrules: one\n\ntwo\n" + notes + "\n\nplease check the release", "please check the release"},
		{"global charter", GlobalCharterHeading + " (global level only: no project node applies to this session):\nrules: plain English\n\nhello", "hello"},
		{"no block", "please check the release", "please check the release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripStartBlock(tc.text); got != tc.want {
				t.Fatalf("StripStartBlock = %q, want %q", got, tc.want)
			}
		})
	}
}
