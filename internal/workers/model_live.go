package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// liveModelTimeout bounds one live harness read. The daemon bounds each
// harness probe itself with harnesses.ModelsTimeout; this leaves room for the
// slow harness to finish and answer.
const liveModelTimeout = 90 * time.Second

// modelTestTimeout bounds one real test turn that a profile add may run.
const modelTestTimeout = 100 * time.Second

// ProfileCheckTimeout bounds the whole live check of a new worker profile: the
// model list reads on the machines and the optional test turn. The daemon
// waits this long plus a margin for the answer (daemon.profileCallWait), so a
// slow check is not reported as a gateway timeout while the add still lands.
const ProfileCheckTimeout = liveModelTimeout + modelTestTimeout + 20*time.Second

// liveModelTTL is how long one live answer is reused for repeat calls.
const liveModelTTL = 5 * time.Minute

// modelCacheEntry is one live model answer kept for repeat calls.
type modelCacheEntry struct {
	result protocol.ModelListResult
	at     time.Time
}

// LiveModels asks one machine's daemon for its harness model list now. It never
// reads the last reported inventory: an offline machine has no live answer. A
// read with models is reused for ModelListTTL, so a profile add followed by a
// picker does not run the harness twice. A failed or empty read is not reused.
func (c *Coordinator) LiveModels(ctx context.Context, node protocol.NodeView, harness, filter string) (protocol.ModelListResult, error) {
	key := node.NodeID + "\x00" + strings.ToLower(harness)
	c.modelMu.Lock()
	cached, haveCached := c.modelCache[key]
	cachedOut := cached.result
	cachedAt := cached.at
	c.modelMu.Unlock()
	if haveCached && time.Since(cachedAt) < liveModelTTL {
		return filterModels(cachedOut, filter), nil
	}

	conn := c.conn(node.NodeID)
	if conn == nil {
		return protocol.ModelListResult{}, fmt.Errorf("machine %s is offline, cannot list live", node.Hostname)
	}
	cctx, cancel := context.WithTimeout(ctx, liveModelTimeout)
	defer cancel()
	raw, err := conn(cctx, protocol.FrameNodeModels, protocol.ModelListRequest{Harness: harness})
	if err != nil {
		if haveCached && protocol.UnknownModelListText(err.Error()) {
			return filterModels(cachedOut, filter), nil
		}
		return protocol.ModelListResult{}, fmt.Errorf("machine %s could not list its models live: %v", node.Hostname, err)
	}
	var out protocol.ModelListResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return protocol.ModelListResult{}, fmt.Errorf("machine %s answered with a bad live model list: %v", node.Hostname, err)
	}
	if liveListUnknown(out) && haveCached {
		return filterModels(cachedOut, filter), nil
	}
	// A failed or empty read is never cached: the next call asks the machine
	// again, so a login or quota that was just fixed is seen at once.
	if cacheableModels(out) {
		c.modelMu.Lock()
		if c.modelCache == nil {
			c.modelCache = map[string]modelCacheEntry{}
		}
		c.modelCache[key] = modelCacheEntry{result: out, at: time.Now()}
		c.modelMu.Unlock()
	}
	return filterModels(out, filter), nil
}

// liveListUnknown reports whether the live answer has no usable list: no
// rows, a killed or empty read, or a row marked unknown.
func liveListUnknown(out protocol.ModelListResult) bool {
	if len(out.Harnesses) == 0 {
		return true
	}
	for _, h := range out.Harnesses {
		if protocol.HarnessModelsUnknown(h) {
			return true
		}
	}
	return false
}

// cacheableModels reports whether a live answer may be reused. An answer with
// an error or no models is a failed read, not a list.
func cacheableModels(out protocol.ModelListResult) bool {
	if len(out.Harnesses) == 0 {
		return false
	}
	for _, h := range out.Harnesses {
		if h.Unknown || h.Error != "" || len(h.Models) == 0 {
			return false
		}
	}
	return true
}

func filterModels(in protocol.ModelListResult, filter string) protocol.ModelListResult {
	out := in
	out.Harnesses = append([]protocol.HarnessModels(nil), in.Harnesses...)
	for i := range out.Harnesses {
		out.Harnesses[i].Models = append([]string(nil), in.Harnesses[i].Models...)
		if filter == "" {
			continue
		}
		kept := out.Harnesses[i].Models[:0]
		for _, id := range out.Harnesses[i].Models {
			if containsFold(id, filter) {
				kept = append(kept, id)
			}
		}
		out.Harnesses[i].Models = kept
	}
	return out
}

func containsFold(s, part string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(part))
}

// testModel asks one machine to run a short real turn with a model.
func (c *Coordinator) testModel(ctx context.Context, node protocol.NodeView, harness, model, effort string) (protocol.ModelTestResult, error) {
	conn := c.conn(node.NodeID)
	if conn == nil {
		return protocol.ModelTestResult{}, fmt.Errorf("machine %s is offline, cannot test the model", node.Hostname)
	}
	cctx, cancel := context.WithTimeout(ctx, modelTestTimeout)
	defer cancel()
	raw, err := conn(cctx, protocol.FrameModelTest, protocol.ModelTestRequest{Harness: harness, Model: model, Effort: effort})
	if err != nil {
		return protocol.ModelTestResult{}, fmt.Errorf("machine %s could not test the model: %v", node.Hostname, err)
	}
	var out protocol.ModelTestResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return protocol.ModelTestResult{}, err
	}
	return out, nil
}
