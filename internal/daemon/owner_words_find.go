package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/niparis/agent-net/internal/protocol"
)

// mayFindOwnerWords lets only repo leads, the chief of staff and the CTO ask.
// The match is a substring match, so any other caller could rebuild the owner's
// private prompts by probing.
func (d *Daemon) mayFindOwnerWords(ctx context.Context, caller string) error {
	if caller == d.ctoReadConn().ls.sessionID {
		return nil
	}
	data, err := d.call(ctx, "query.session_get", protocol.SessionGetRequest{Session: caller, Caller: caller})
	if err != nil {
		return err
	}
	var got protocol.SessionGetResult
	if err := json.Unmarshal(data, &got); err != nil {
		return err
	}
	if !got.Session.RepoLead && !got.Chief {
		return errors.New("agent_owner_words_find is only for repo leads, the chief of staff and the CTO")
	}
	return nil
}

// ownerWordsCheck asks whether the owner typed the quote, for the caller's
// session. It runs the check a worker start runs, so the answer agrees with
// what a start would accept. It names where and when, and never the text.
// It changes nothing: the owner's words only count here, they grant nothing.
func (d *Daemon) ownerWordsCheck(ctx context.Context, caller, quote string) (protocol.OwnerWordsCheck, error) {
	out, err := d.ownerWordsAnswer(ctx, caller, quote)
	// One line per call. The quote is never logged, only its length: a caller
	// that probes for the owner's words must leave no copy of them here.
	d.Logf("owner_words_find session=%s quote_chars=%d found=%t", caller, utf8.RuneCountInString(quote), out.Found)
	return out, err
}

// ownerWordsAnswer is the answer of ownerWordsCheck, without the log line.
func (d *Daemon) ownerWordsAnswer(ctx context.Context, caller, quote string) (protocol.OwnerWordsCheck, error) {
	src, ok, err := d.checkOwnerWords(ctx, caller, quote)
	if err != nil || !ok {
		return protocol.OwnerWordsCheck{}, err
	}
	source := "typed"
	if src.message {
		source = protocol.OwnerWordsSourceMessage
	}
	return protocol.OwnerWordsCheck{
		Found:       true,
		SessionID:   src.session,
		SessionName: d.sessionName(ctx, src.session),
		At:          src.at.UTC().Format(time.RFC3339),
		Source:      source,
	}, nil
}
