package gateway

import (
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/diagnostics"
	"github.com/niparis/agent-net/internal/protocol"
)

func (g *Gateway) slowLoop(name string, start time.Time, steps ...*slowSteps) {
	diagnostics.Slow(start, func(ms int64) {
		kv := []any{"loop", name, "ms", ms}
		for _, s := range steps {
			kv = append(kv, "step", s.String())
		}
		g.logLine("slow", kv...)
	})
}

// slowSteps finds the slowest step of one loop pass, so that a slow pass names
// its cause.
type slowSteps struct {
	step, worst string
	at          time.Time
	took        time.Duration
}

// begin ends the running step and starts the next one.
func (s *slowSteps) begin(step string) {
	now := time.Now()
	if s.step != "" && now.Sub(s.at) >= s.took {
		s.worst, s.took = s.step, now.Sub(s.at)
	}
	s.step, s.at = step, now
}

func (s *slowSteps) String() string {
	s.begin("")
	return fmt.Sprintf("%s:%dms", s.worst, s.took.Milliseconds())
}

func (g *Gateway) logStepDispatchCount() {
	if dc := g.deliveryCoord.Load(); dc != nil {
		if count := dc.SwapDispatchRuns(); count > 60 {
			g.logLine("step.dispatch_count", "level", "debug", "count", count)
		}
	}
}

// finishRequest ends the timing of one request frame: the slow log line and
// the request counters (request_stats.go). sent is the size of the response.
func (g *Gateway) finishRequest(h protocol.Header, node string, start time.Time, sent *int) {
	g.slowRequest(h.Type, node, start)
	if g.reqs != nil {
		now := time.Now()
		g.reqs.record(h.Type, h.Via, now, now.Sub(start), *sent)
	}
}

func (g *Gateway) slowRequest(method, node string, start time.Time) {
	diagnostics.Slow(start, func(ms int64) { g.logLine("slow", "method", method, "ms", ms, "node", node) })
}
