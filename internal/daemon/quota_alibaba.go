package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/quotaaxi"
)

// The Alibaba token plan is read with bl, not with quota-axi. quota-axi knows
// only the weekly fields of bl's usage JSON, so it rejects bl's current monthly
// reading. The daemon runs bl itself and turns its answer into the one-window
// row that the picker and the TUI already read.

const alibabaProvider = "alibaba"

// blUsageArgs is the one bl command that reads the Alibaba quota.
var blUsageArgs = []string{"usage", "token-plan", "--output", "json"}

// errBLNotFound says bl is not on the quota reader's search path.
var errBLNotFound = errors.New("bl was not found on this machine, so agent-net cannot read the Alibaba quota")

// findBL finds bl on the quota reader's search path. The test binary replaces
// it (TestMain), so no test runs the owner's bl.
var findBL = searchBL

func searchBL(env []string) (string, error) {
	var path string
	for _, item := range env {
		if value, ok := strings.CutPrefix(item, "PATH="); ok {
			path = value
			break
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		bin := filepath.Join(dir, "bl")
		if st, err := os.Stat(bin); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return bin, nil
		}
	}
	return "", errBLNotFound
}

// blTokenPlanUsage is the part of bl's usage JSON that agent-net reads.
type blTokenPlanUsage struct {
	Per1MonthPercentage *float64 `json:"per1MonthPercentage"`
	Per1MonthResetTime  *int64   `json:"per1MonthResetTime"`
	Per1WeekPercentage  *float64 `json:"per1WeekPercentage"`
	Per1WeekResetTime   *int64   `json:"per1WeekResetTime"`
	HasQuotaData        *bool    `json:"hasQuotaData"`
}

// parseBLTokenPlan turns bl's token-plan usage JSON into the Alibaba row. The
// monthly window is read first. The older weekly fields are read the same way
// when bl sends no monthly one.
func parseBLTokenPlan(raw []byte) (protocol.QuotaProvider, error) {
	row := protocol.QuotaProvider{Provider: alibabaProvider, Plan: "token-plan"}
	var in blTokenPlanUsage
	if err := json.Unmarshal(raw, &in); err != nil {
		return row, errors.New("bl printed output that agent-net cannot read")
	}
	if in.HasQuotaData != nil && !*in.HasQuotaData {
		return row, errors.New("bl has no token-plan quota data for this login")
	}
	w := protocol.QuotaWindow{ID: "per1Month", Label: "month", Kind: "monthly"}
	percent, reset := in.Per1MonthPercentage, in.Per1MonthResetTime
	if percent == nil {
		w = protocol.QuotaWindow{ID: "per1Week", Label: "week", Kind: "weekly"}
		percent, reset = in.Per1WeekPercentage, in.Per1WeekResetTime
	}
	if percent == nil {
		return row, errors.New("bl printed no token-plan usage")
	}
	used, ok := blPercentUsed(*percent)
	if !ok {
		return row, errors.New("bl printed a token-plan usage value that agent-net cannot read")
	}
	w.PercentUsed = used
	w.Exhausted = protocol.QuotaWindowUsedUp(w)
	if reset != nil && *reset > 0 {
		w.ResetsAt = *reset / 1000
	}
	row.Windows = []protocol.QuotaWindow{w}
	return row, nil
}

// blPercentUsed reads bl's percentage. A value from 0 to 1 is a fraction of the
// window (1 means all of it is used). A value above 1 is already a percentage.
func blPercentUsed(v float64) (float64, bool) {
	switch {
	case v >= 0 && v <= 1:
		return v * 100, true
	case v > 1 && v <= 100:
		return v, true
	}
	return 0, false
}

// readAlibabaBL runs bl with the same search path and environment as
// quota-axi, and returns the Alibaba row. Its failure text is bl's own first
// line, so a missing login keeps the CLI's words.
func readAlibabaBL(ctx context.Context, quotaPath string) (protocol.QuotaProvider, error) {
	env, err := quotaaxi.NodeExecEnv(quotaPath)
	if err != nil {
		return protocol.QuotaProvider{}, fmt.Errorf("bl could not run: %v", err)
	}
	bin, err := findBL(env)
	if err != nil {
		return protocol.QuotaProvider{}, err
	}
	rctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, bin, blUsageArgs...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// A wrapper script can keep stdout open after the context kills it.
	cmd.WaitDelay = time.Second
	raw, err := cmd.Output()
	if err != nil {
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			return protocol.QuotaProvider{}, fmt.Errorf("bl did not answer within %s", quotaTimeout)
		}
		message := fmt.Sprintf("bl failed: %v", err)
		if line := firstStderrLine(stderr.Bytes()); line != "" {
			message += ": " + line
		}
		if protocol.IsNetworkError(message) {
			return protocol.QuotaProvider{}, errors.New("Alibaba quota could not be checked because of a network error")
		}
		return protocol.QuotaProvider{}, errors.New(message)
	}
	return parseBLTokenPlan(raw)
}

// applyAlibabaReading puts bl's Alibaba row in place of quota-axi's. When bl
// fails, the row carries the reason as its error. When bl is missing, a good
// quota-axi row stays. A broken quota-axi row is replaced, so it shows that bl
// is missing. When quota-axi reported no Alibaba row, nothing is added, so an
// owner who never used Alibaba sees no new row.
func applyAlibabaReading(ctx context.Context, quotaPath string, q *protocol.Quotas) {
	row, err := readAlibabaBL(ctx, quotaPath)
	if err != nil {
		if errors.Is(err, errBLNotFound) {
			existing, ok := q.Provider(alibabaProvider)
			if !ok {
				return
			}
			if existing.Error == "" && len(existing.Windows) > 0 {
				return
			}
		}
		row = protocol.QuotaProvider{Provider: alibabaProvider, Plan: "token-plan", Windows: []protocol.QuotaWindow{}, Error: err.Error()}
	}
	for i := range q.Providers {
		if q.Providers[i].Provider == alibabaProvider {
			q.Providers[i] = row
			return
		}
	}
	q.Providers = append(q.Providers, row)
}
