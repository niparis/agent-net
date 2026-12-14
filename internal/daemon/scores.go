package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// gatewayError keeps the gateway's one-line refusal, so an owner-only write
// says why it was refused.
func gatewayError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("gateway answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
}

// optBody turns an optional change into a request body: a nil change is a read.
func optBody[T any](p *T) any {
	if p == nil {
		return nil
	}
	return p
}

// gatewayJSON reads path from the gateway, or writes putBody when it is not nil.
// A write carries the owner header, and Content-Type only when setContentType is set.
func gatewayJSON[T any](ctx context.Context, d *Daemon, path string, putBody any, setContentType bool, maxBytes int64) (T, error) {
	var out T
	c, ok := d.integrationsClient()
	if !ok {
		return out, errNotConnected
	}
	method := http.MethodGet
	var body io.Reader
	if putBody != nil {
		method = http.MethodPut
		raw, err := json.Marshal(putBody)
		if err != nil {
			return out, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, body)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		if setContentType {
			req.Header.Set("Content-Type", "application/json")
		}
		ownerWriteHeader(req, ctx)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return out, gatewayError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, maxBytes)).Decode(&out)
	return out, err
}

func (d *Daemon) scores(ctx context.Context, change *protocol.ScoreSetRequest) ([]protocol.ModelScore, error) {
	return gatewayJSON[[]protocol.ModelScore](ctx, d, "/v1/scores", optBody(change), true, 1<<20)
}

func (d *Daemon) difficulty(ctx context.Context, change map[string]float64) (map[string]float64, error) {
	var body any
	if change != nil {
		body = change
	}
	return gatewayJSON[map[string]float64](ctx, d, "/v1/difficulty", body, false, 4096)
}

func (d *Daemon) workerRotation(ctx context.Context) (protocol.WorkerRotation, error) {
	return gatewayJSON[protocol.WorkerRotation](ctx, d, "/v1/worker-rotation", nil, false, 1<<20)
}

// pickerAnalysis reads the picker's cell table from the gateway: every model key
// with every bucket, the bucket means, the settings in use and each profile's
// benchmark ceiling.
func (d *Daemon) pickerAnalysis(ctx context.Context) (protocol.PickerAnalysis, error) {
	return gatewayJSON[protocol.PickerAnalysis](ctx, d, "/v1/picker", nil, false, 4<<20)
}

func (d *Daemon) scoresWeekly(ctx context.Context) ([]protocol.ScoresWeeklyRow, error) {
	return gatewayJSON[[]protocol.ScoresWeeklyRow](ctx, d, "/v1/scores-weekly", nil, false, 1<<20)
}

func (d *Daemon) workerProviders(ctx context.Context, change *protocol.WorkerProviders) (protocol.WorkerProviders, error) {
	return gatewayJSON[protocol.WorkerProviders](ctx, d, "/v1/worker-providers", optBody(change), false, 4096)
}

func (d *Daemon) protectedProviders(ctx context.Context, change *protocol.ProtectedProviders) (protocol.ProtectedProviders, error) {
	out, err := gatewayJSON[protocol.ProtectedProviders](ctx, d, "/v1/protected-providers", optBody(change), false, 8192)
	if err == nil && out.Providers == nil {
		out.Providers = []string{}
	}
	return out, err
}

func (d *Daemon) workerFloors(ctx context.Context, change *protocol.WorkerFloors) (protocol.WorkerFloors, error) {
	return gatewayJSON[protocol.WorkerFloors](ctx, d, "/v1/worker-floors", optBody(change), false, 8192)
}
