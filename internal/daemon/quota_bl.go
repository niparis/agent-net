package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/blcli"
	"github.com/niparis/agent-net/internal/protocol"
)

// quota-axi cannot read the Alibaba token plan from bl (it reports
// bl_usage_malformed_json). bl itself prints the one monthly window as JSON, so
// the daemon asks bl directly in the same quota loop and puts that window in
// place of whatever quota-axi says for alibaba. Every other provider stays on
// quota-axi.

const (
	// blTimeout bounds one bl run. bl answers from the local login with one
	// short call.
	blTimeout = 20 * time.Second
	// blProvider is the quota provider that bl serves.
	blProvider = "alibaba"
	// blWindowID is the monthly window id quota-axi uses for the same window.
	blWindowID = "included_usage"
)

// blChoice finds bl. It is replaced in tests.
var blChoice = blcli.Find

// applyBlQuota replaces the alibaba provider in q with the reading bl makes.
// When bl is missing, not signed in, or prints something agent-net cannot
// read, q keeps quota-axi's alibaba entry.
func (d *Daemon) applyBlQuota(ctx context.Context, q *protocol.Quotas) {
	path, ok := blChoice()
	if !ok {
		d.noteBl("no bl found; alibaba stays as quota-axi reports it")
		return
	}
	rctx, cancel := context.WithTimeout(ctx, blTimeout)
	defer cancel()
	plan, err := blcli.ReadTokenPlan(rctx, path)
	if err != nil {
		d.noteBl(fmt.Sprintf("%v; alibaba stays as quota-axi reports it", err))
		return
	}
	p := blQuotaProvider(plan)
	for i := range q.Providers {
		if strings.EqualFold(q.Providers[i].Provider, blProvider) {
			q.Providers[i] = p
			d.noteBl("alibaba token-plan read from " + path)
			return
		}
	}
	q.Providers = append(q.Providers, p)
	d.noteBl("alibaba token-plan read from " + path)
}

// noteBl writes one log line when the bl source changes. The same state on
// every 5 minute run would only fill the log.
func (d *Daemon) noteBl(text string) {
	if d.quota.noteBlState(text) {
		d.Logf("bl: %s", text)
	}
}

// noteBlState records the bl outcome and reports whether it is new.
func (q *quotaState) noteBlState(state string) bool {
	q.lock()
	defer q.unlock()
	if q.blState == state {
		return false
	}
	q.blState = state
	return true
}

// blQuotaProvider turns bl's monthly window into a provider reading. A missing
// reset time stays 0, which the reports show as unknown.
func blQuotaProvider(plan blcli.TokenPlan) protocol.QuotaProvider {
	used := 0.0
	if plan.Per1MonthPercentage != nil {
		used = clampPercent(*plan.Per1MonthPercentage * 100)
	}
	w := protocol.QuotaWindow{
		ID:          blWindowID,
		Label:       "month",
		Kind:        "monthly",
		PercentUsed: used,
		Exhausted:   used >= 100,
	}
	if plan.Per1MonthResetTime != nil && *plan.Per1MonthResetTime > 0 {
		w.ResetsAt = *plan.Per1MonthResetTime / 1000
	}
	return protocol.QuotaProvider{
		Provider: blProvider,
		Plan:     "token-plan",
		Windows:  []protocol.QuotaWindow{w},
	}
}
