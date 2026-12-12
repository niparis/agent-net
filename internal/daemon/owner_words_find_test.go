package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ownerWordsAnswer is what the owner_words_find method answers. It has no
// field for the text, and the tests also check the raw answer for it.
type ownerWordsAnswer struct {
	Found       bool   `json:"found"`
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	At          string `json:"at"`
	Source      string `json:"source"`
}

// askOwnerWords asks the daemon whether the owner typed the quote, as the
// caller's session. It returns the answer and the raw JSON of the answer.
func askOwnerWords(t *testing.T, pi *localClient, quote string) (ownerWordsAnswer, string) {
	t.Helper()
	res, err := pi.call(protocol.MethodOwnerWordsFind, map[string]string{"quote": quote})
	if err != nil {
		t.Fatalf("owner_words_find %q: %v", quote, err)
	}
	var a ownerWordsAnswer
	if err := json.Unmarshal(res, &a); err != nil {
		t.Fatalf("owner_words_find answer %s: %v", res, err)
	}
	return a, string(res)
}

// The owner typed a quote in a session on another machine. The caller asks
// whether he typed it. The answer names the session and the time, and never
// the text.
func TestOwnerWordsFindNamesWhereAndWhenHeTyped(t *testing.T) {
	g, w, pi, _ := overrideNode(t)
	other := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, leadID := helloPi(t, other, "lead", newRepo(t, "lab"), true)
	const typed = "please start a Codex worker on M2Max for this"
	other.d.rememberOwnerPrompt(leadID, typed)
	eventually(t, "the gateway keeps the owner's words", func() bool {
		found, err := g.gw.Store().FindOwnerWords("codex worker on m2max")
		return err == nil && found.Found
	})

	a, raw := askOwnerWords(t, pi, "codex worker on m2max")
	if !a.Found || a.SessionID != leadID || a.Source != "typed" {
		t.Fatalf("the quote he typed on another machine was not named: %+v", a)
	}
	if want := w.d.sessionName(context.Background(), leadID); a.SessionName != want || want == "" {
		t.Fatalf("session_name %q, want %q", a.SessionName, want)
	}
	at, err := time.Parse(time.RFC3339, a.At)
	if err != nil || time.Since(at) < 0 || time.Since(at) > protocol.OwnerWordsWindow {
		t.Fatalf("at %q is not a time in the last 3 hours: %v", a.At, err)
	}
	if strings.Contains(raw, "please start") {
		t.Fatalf("the answer carries the owner's text: %s", raw)
	}
}

// A quote the owner did not type is not found, and the answer names no session.
func TestOwnerWordsFindSaysNoForWordsHeDidNotType(t *testing.T) {
	_, w, pi, _ := overrideNode(t)
	ctoOwnerSays(t, w.d, "fix the login page first")

	a, raw := askOwnerWords(t, pi, "an opus worker on the mac")
	if a.Found || a.SessionID != "" || a.At != "" {
		t.Fatalf("a quote he did not type was found: %s", raw)
	}
}

// An in-person message the owner sent to the caller counts, and the answer
// names the caller as the session, with the source message.
func TestOwnerWordsFindNamesAnInPersonMessage(t *testing.T) {
	_, w, pi, piID := overrideNode(t)
	sendOwnerMessage(t, w, pi, piID, replayOwnerMessage)

	a, raw := askOwnerWords(t, pi, "use opus for the replay work")
	if !a.Found || a.SessionID != piID || a.Source != protocol.OwnerWordsSourceMessage {
		t.Fatalf("the in-person message to the caller was not named: %s", raw)
	}
	if strings.Contains(raw, "use opus") {
		t.Fatalf("the answer carries the owner's text: %s", raw)
	}
}

// The CTO reads the same answer. The owner's words typed in the CTO chat name
// the CTO's own session.
func TestOwnerWordsFindForTheCTONamesItsChat(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctoOwnerSays(t, n.d, "fix the login page first")

	res, err := n.d.runCTOToolRaw(context.Background(), "agent_owner_words_find", json.RawMessage(`{"quote":"fix the login page first"}`))
	if err != nil {
		t.Fatalf("agent_owner_words_find for the CTO: %v", err)
	}
	raw, _ := json.Marshal(res)
	var a ownerWordsAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("CTO answer %s: %v", raw, err)
	}
	if !a.Found || a.SessionID != n.d.ctoSessionID() || a.Source != "typed" {
		t.Fatalf("the CTO chat's words were not named: %s", raw)
	}
}

// Only repo leads, the chief of staff and the CTO may ask: anyone else could rebuild the owner's
// prompts by probing substrings. The first session in a repo is its lead, so a
// second one is a plain session. A lead's start on owner_words is not this
// tool, and neither is a plain session's.
func TestOwnerWordsFindRefusesWorkersAndPlainSessions(t *testing.T) {
	_, w, pi, piID := overrideNode(t)
	const typed = "fix the login page first"
	ctoOwnerSays(t, w.d, typed)
	if a, raw := askOwnerWords(t, pi, typed); !a.Found {
		t.Fatalf("the repo lead was not answered: %s", raw)
	}
	member, _ := helloPi(t, w.node, "member", w.d.sessionByID(piID).info.Repo.Root, true)
	started := overrideStartOnWords(t, pi, typed)
	worker := &localConn{d: w.d, client: "mcp", ls: &localSession{sessionID: started.SessionID}}

	for who, ask := range map[string]func() (any, error){
		"a plain session": func() (any, error) {
			return member.call(protocol.MethodOwnerWordsFind, map[string]string{"quote": typed})
		},
		"a worker": func() (any, error) {
			return worker.dispatch(context.Background(), protocol.MethodOwnerWordsFind, json.RawMessage(`{"quote":"`+typed+`"}`))
		},
	} {
		if res, err := ask(); err == nil || !strings.Contains(err.Error(), "repo leads, the chief of staff and the CTO") {
			t.Errorf("%s was not refused: %v %s", who, err, res)
		}
	}
}

// The chief of staff is often not a repo lead, and checking the owner's words
// is the chief's job.
func TestOwnerWordsFindAnswersTheChief(t *testing.T) {
	g, w, _, piID := overrideNode(t)
	const typed = "fix the login page first"
	ctoOwnerSays(t, w.d, typed)
	chief, chiefID := helloPi(t, w.node, "chief", w.d.sessionByID(piID).info.Repo.Root, true)
	if err := g.gw.Store().SetChief(protocol.ChiefSetRequest{SessionID: chiefID}, "owner"); err != nil {
		t.Fatal(err)
	}

	if a, raw := askOwnerWords(t, chief, typed); !a.Found {
		t.Fatalf("the chief was not answered: %s", raw)
	}
}

// The gateway cannot be asked. That is an error, not "not typed": the owner
// may have typed the words on another machine.
func TestOwnerWordsFindErrorsWhenTheGatewayCannotBeAsked(t *testing.T) {
	_, _, pi, _ := overrideNodeWith(t, shortSet, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == protocol.FrameOwnerWordsFind {
				return nil, true, errors.New("gateway unreachable")
			}
			return nil, false, nil
		}
	})
	if res, err := pi.call(protocol.MethodOwnerWordsFind, map[string]string{"quote": "codex worker on m2max"}); err == nil {
		t.Fatalf("a gateway failure was answered as a quote not typed: %s", res)
	}
}

// Each check leaves one log line with the caller session, the quote's length
// in characters and whether it was found. The quote itself never reaches the
// log, so a caller that probes for the owner's words leaves no copy of them.
func TestOwnerWordsFindLogsOneLineWithoutTheQuote(t *testing.T) {
	_, w, pi, piID := overrideNode(t)
	const typed = "fix the login page first"
	ctoOwnerSays(t, w.d, typed)

	askOwnerWords(t, pi, typed)
	logs := w.logs.String()
	if n := strings.Count(logs, "owner_words_find session="); n != 1 {
		t.Fatalf("%d owner_words_find log lines, want 1:\n%s", n, logs)
	}
	want := fmt.Sprintf("owner_words_find session=%s quote_chars=%d found=true", piID, len([]rune(typed)))
	if !strings.Contains(logs, want) {
		t.Fatalf("log has no %q:\n%s", want, logs)
	}
	if strings.Contains(logs, typed) {
		t.Fatalf("the log carries the quote:\n%s", logs)
	}
}
