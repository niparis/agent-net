package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

// The MCP registry tools: the test tool, and the registered servers' tools,
// added and removed at run time as `<server>__<tool>`. The SDK sends
// notifications/tools/list_changed to the client on every change.

type mcpNameIn struct {
	Name string `json:"name" jsonschema:"the server name from agent_mcp_servers_find"`
}

func addRegistryTools(s *mcp.Server, run func(context.Context, string, any) (any, error)) {
	tool := func(name, desc string) *mcp.Tool { return &mcp.Tool{Name: name, Description: desc} }

	mcp.AddTool(s, tool("agent_mcp_test",
		"Check a registered MCP server now: its host connects, lists the tools and reports health."),
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpNameIn) (*mcp.CallToolResult, any, error) {
			out, err := run(ctx, "mcp_test", in)
			return nil, out, err
		})
}

// ---- dynamic tools ----

// Dynamic keeps the registered servers' tools in step with the registry.
type Dynamic struct {
	s    *mcp.Server
	call Caller

	mu   sync.Mutex
	have map[string]string // tool name -> fingerprint
}

func NewDynamic(s *mcp.Server, call Caller) *Dynamic {
	return &Dynamic{s: s, call: call, have: map[string]string{}}
}

// Refresh reads the registry and adds, updates and removes tools to match.
// On an error it changes nothing.
func (d *Dynamic) Refresh(ctx context.Context) error {
	raw, err := d.call(ctx, "mcp_tools", nil)
	if err != nil {
		return err
	}
	var r struct {
		Servers []protocol.MCPServer `json:"servers"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return err
	}
	want := map[string]*mcp.Tool{}
	fp := map[string]string{}
	for _, srv := range r.Servers {
		for _, t := range srv.Tools {
			name := srv.Name + "__" + t.Name
			desc := fmt.Sprintf("[%s on %s] %s", srv.Name, srv.Hostname, t.Description)
			if !srv.HostOnline {
				desc = fmt.Sprintf("[%s on %s, unavailable: host %s offline] %s", srv.Name, srv.Hostname, srv.Hostname, t.Description)
			}
			want[name] = &mcp.Tool{Name: name, Description: desc, InputSchema: objectSchema(t.InputSchema)}
			fp[name] = desc + string(t.InputSchema)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var gone []string
	for name := range d.have {
		if _, ok := want[name]; !ok {
			gone = append(gone, name)
		}
	}
	sort.Strings(gone)
	if len(gone) > 0 {
		d.s.RemoveTools(gone...)
		for _, n := range gone {
			delete(d.have, n)
		}
	}
	for _, srv := range r.Servers {
		for _, t := range srv.Tools {
			name := srv.Name + "__" + t.Name
			if d.have[name] == fp[name] {
				continue
			}
			server, tool := srv.Name, t.Name
			d.s.AddTool(want[name], func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return d.invoke(ctx, server, tool, req.Params.Arguments), nil
			})
			d.have[name] = fp[name]
		}
	}
	return nil
}

func (d *Dynamic) invoke(ctx context.Context, server, tool string, args json.RawMessage) *mcp.CallToolResult {
	raw, err := d.call(ctx, "mcp_call", protocol.MCPCall{Server: server, Tool: tool, Arguments: args})
	if err != nil {
		return errResult(err.Error())
	}
	var res mcp.CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return errResult("unreadable answer from the MCP server: " + err.Error())
	}
	return &res
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// objectSchema makes sure the schema the SDK sees is an object schema.
func objectSchema(raw json.RawMessage) any {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil || m["type"] != "object" {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return m
}

// Watch refreshes on every trigger and every interval, until ctx ends. After
// a failed refresh (the daemon is down, or has not found this session yet) it
// retries sooner, with a growing delay. A trigger (the registry changed, or a
// server changed its resources or prompts) also tells the client to list
// resources and prompts again.
func (d *Dynamic) Watch(ctx context.Context, trigger <-chan struct{}, every time.Duration) {
	retry := time.Second
	var refusal helloRetry
	wait := time.Duration(0)
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-trigger:
			notifyFeaturesChanged(d.s)
		case <-t.C:
		}
		t.Stop()
		if err := d.Refresh(ctx); err != nil {
			if isHelloRefused(err) {
				var stop bool
				wait, stop = refusal.next(err, every, max(every, 5*time.Minute))
				if stop {
					return
				}
			} else {
				refusal = helloRetry{}
				wait, retry = min(retry, every), min(retry*2, every)
			}
		} else {
			refusal = helloRetry{}
			wait, retry = every, time.Second
		}
	}
}
