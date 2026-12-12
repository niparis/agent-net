package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/niparis/agent-net/internal/protocol"
)

// dispatchOwnerWords serves agent_owner_words_find. ok is false for other
// methods.
func (lc *localConn) dispatchOwnerWords(ctx context.Context, client, method string, raw json.RawMessage) (res any, ok bool, err error) {
	if method != protocol.MethodOwnerWordsFind {
		return nil, false, nil
	}
	var p protocol.OwnerWordsCheckArgs
	if len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &p) != nil {
		return nil, true, errors.New("bad agent_owner_words_find params")
	}
	sid, _, err := lc.callerSession(client, method)
	if err != nil {
		return nil, true, err
	}
	res, err = lc.d.ownerWordsCheck(ctx, sid, p.Quote)
	return res, true, err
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
