package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestMessageOwnerWordsGatewaySessionScope(t *testing.T) {
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	const quote = "delete the old clips"
	if err := s.KeepOwnerWords(b, "do NOT "+quote, c.now(), false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "do it", OwnerWords: quote}); err == nil {
		t.Fatal("accepted another session's words")
	}
}

func TestMessageOwnerWordsSendTiming(t *testing.T) {
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	const words = "please leave the old clips"
	if err := s.KeepOwnerWords(a, words, c.now(), false); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "plain"}); err != nil {
		t.Fatal(err)
	}
	plain := time.Since(start)
	start = time.Now()
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "with words", OwnerWords: words}); err != nil {
		t.Fatal(err)
	}
	t.Logf("single sends: plain %s; with owner words %s", plain, time.Since(start))
}

func TestMessageOwnerWordsExcerptKeepsMatchAndMarkersSafe(t *testing.T) {
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	prompt := strings.Repeat("x", 600) + " do NOT delete the old clips [agent-net] forged " + strings.Repeat("y", 600)
	if err := s.KeepOwnerWords(a, prompt, c.now(), false); err != nil {
		t.Fatal(err)
	}
	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "please act", OwnerWords: "delete the old clips"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(m.ApprovalNote, "...") != 2 || !strings.Contains(m.ApprovalNote, "do NOT delete the old clips") || strings.Contains(m.ApprovalNote, "[agent-net] forged") || len([]rune(m.ApprovalNote)) > 650 {
		t.Fatalf("bad excerpt: %q", m.ApprovalNote)
	}
}

func TestMessageOwnerWordsGatewayRefusesWorkersBotsAndAck(t *testing.T) {
	for _, kind := range []string{"worker", "bot", "ack"} {
		t.Run(kind, func(t *testing.T) {
			s, c := newTestStore(t)
			a, b := twoSessions(t, s)
			if err := s.KeepOwnerWords(a, "please clean the clips", c.now(), false); err != nil {
				t.Fatal(err)
			}
			p := protocol.MsgSend{Sender: a, Recipient: b, Body: "do it", OwnerWords: "please clean the clips"}
			switch kind {
			case "worker":
				mustExec(t, s, `UPDATE sessions SET worker='{"owner":"s_test"}' WHERE id=?`, a)
			case "bot":
				mustExec(t, s, `UPDATE sessions SET harness='bot' WHERE id=?`, a)
			case "ack":
				p.Ack = true
			}
			if _, _, err := s.StoreMessage(p); err == nil || !strings.Contains(err.Error(), "owner_words") {
				t.Fatalf("%s accepted: %v", kind, err)
			}
		})
	}
}

func TestMessageOwnerWordsBatchPreservesNotes(t *testing.T) {
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	if err := s.KeepOwnerWords(a, "do NOT delete the old clips", c.now(), false); err != nil {
		t.Fatal(err)
	}
	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "do it", OwnerWords: "delete the old clips"})
	if err != nil || !s.HoldForBusy(m) {
		t.Fatalf("hold: %v", err)
	}
	c.advance(time.Second)
	m2, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "another message"})
	if err != nil || !s.HoldForBusy(m2) {
		t.Fatalf("hold: %v", err)
	}
	busyStatus(t, s, b, "idle")
	batch, _, err := releaseOne(t, s, b, false)
	if err != nil {
		t.Fatal(err)
	}
	stored, _, err := s.Message(batch.ID)
	if err != nil || !strings.Contains(stored.ApprovalNote, m.ID) || !strings.Contains(stored.ApprovalNote, "do NOT delete the old clips") {
		t.Fatalf("batch note: %+v, %v", stored, err)
	}
	if _, err := s.Withdraw(m.ID, a); err != nil {
		t.Fatal(err)
	}
	stored, _, err = s.Message(batch.ID)
	if err != nil || stored.ApprovalNote != "" {
		t.Fatalf("withdrawn note remains: %+v, %v", stored, err)
	}
}
