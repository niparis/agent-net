package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/client"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// ownerWordsProperty is the quote of what the owner typed. The
// daemon checks it against his prompts: a verified quote makes the change run
// at once, with no stored ask (decision 0165).
var ownerWordsProperty = map[string]any{"type": "string", "description": "Owner's exact words asking for this"}

// ctoCatalogTools is the CTO role catalog by name, built once.
var ctoCatalogTools = func() map[string]toolcatalog.Tool {
	out := map[string]toolcatalog.Tool{}
	for _, tool := range toolcatalog.ForRole(toolcatalog.RoleCTO) {
		out[tool.Name] = tool
	}
	return out
}()

// CTOArguments validates a call against the schema the CTO server advertises.
// An internal concrete name validates against the action that routes to it.
func CTOArguments(name string, raw json.RawMessage) error {
	if tool, ok := ctoCatalogTools[name]; ok {
		if CTOActionField(name) != "" {
			return ValidateCTOActionSchema(name, raw)
		}
		schema, err := resolveCTOSchema(tool.InputSchema)
		if err != nil {
			return err
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		return schema.Validate(value)
	}
	spec, ok := CTOActionByConcrete(name)
	if !ok {
		return fmt.Errorf("unknown CTO tool %q", name)
	}
	var args map[string]any
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil || args == nil {
			return fmt.Errorf("arguments must be an object")
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	return validateCTOActionSpec(ctoCatalogTools[spec.Tool].InputSchema, spec, args, false)
}

// NewCTO is deliberately separate from the network MCP registry. It lists the
// catalog tools of the CTO role.
func NewCTO(call Caller, version string, note ...func(context.Context) string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "agent-net-cto", Version: version}, nil)
	s.AddReceivingMiddleware(renamedTools())
	if len(note) > 0 && note[0] != nil {
		s.AddReceivingMiddleware(staleToolsNote(note[0]))
	}
	inner := call
	call = func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		raw, err := inner(ctx, method, params)
		if err != nil {
			return raw, err
		}
		// The daemon wraps each tool result as {"kind":"result","value":...}.
		var wrapped struct {
			Kind  string          `json:"kind"`
			Value json.RawMessage `json:"value"`
		}
		if json.Unmarshal(raw, &wrapped) == nil && wrapped.Kind == "result" && wrapped.Value != nil {
			return wrapped.Value, nil
		}
		return raw, nil
	}
	addTool := func(tool *mcp.Tool, handler mcp.ToolHandler) { s.AddTool(tool, handler) }
	addCTOV2Tools(s, call, addTool)
	addCTOSharedTools(s, call, addTool)
	addCTOOpTools(s, call, addTool)
	filterCatalogTools(s, toolcatalog.RoleCTO)
	return s
}

type ctoToolAdder func(*mcp.Tool, mcp.ToolHandler)

// CTOToolNames returns the listed CTO tool names, sorted: the catalog tools of
// the CTO role plus the two op tier tools.
func CTOToolNames() []string {
	tools := toolcatalog.ForRole(toolcatalog.RoleCTO)
	names := make([]string, 0, len(tools)+2)
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	names = append(names, "cto_ops_list", "cto_op")
	sort.Strings(names)
	return names
}

func RunCTO(ctx context.Context, socket, version string) error {
	logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "agent-net cto: "+format+"\n", a...) }
	conn := newStdioConn(0, os.Stdout, takeHandover(logf), logf)
	go conn.readLoop()
	exe, _ := os.Executable()
	opts := Options{Version: version, Exe: exe, NoAutoUpgrade: os.Getenv("AGENT_NET_NO_AUTO_UPGRADE") == "1"}
	sw := newSwitcher(opts, conn, logf)
	var note staleNote
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go sw.watch(watchCtx)
	ch, err := dialCTOChannel(ctx, socket, func(v string) {
		note.observeVersion(version, v)
	})
	if err != nil {
		return err
	}
	defer ch.close()
	s := NewCTO(func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		return ch.call(ctx, "cto_tool", map[string]any{"name": method, "arguments": params})
	}, version, func(context.Context) string { return note.takeNote() })
	return s.Run(ctx, stdioTransport{conn})
}

// ctoReconnectWait bounds how long the CTO channel waits for the daemon, at
// start and after its connection drops. The daemon restarts on every
// automatic upgrade, and the CTO's Claude job, with this process, outlives it.
const ctoReconnectWait = 30 * time.Second

// ctoChannel is the CTO's connection to the daemon. It dials again and says
// hello again when the connection drops, so a daemon restart does not leave
// the CTO without its tools.
type ctoChannel struct {
	socket  string
	onHello func(string)
	mu      sync.Mutex
	c       *client.Client
}

func dialCTOChannel(ctx context.Context, socket string, onHello ...func(string)) (*ctoChannel, error) {
	ch := &ctoChannel{socket: socket}
	if len(onHello) > 0 {
		ch.onHello = onHello[0]
	}
	if err := ch.connect(ctx); err != nil {
		return nil, err
	}
	return ch, nil
}

// connect dials and says hello, retrying while the daemon is unreachable. A
// refusal from the daemon (not the CTO's process tree) is final.
func (ch *ctoChannel) connect(ctx context.Context) error {
	deadline := time.Now().Add(ctoReconnectWait)
	for {
		c, err := client.Dial(ch.socket)
		if err == nil {
			var raw json.RawMessage
			raw, err = c.Call(ctx, "hello", map[string]string{"client": "cto-mcp"})
			if err == nil {
				var hello struct {
					Version string `json:"version"`
				}
				_ = json.Unmarshal(raw, &hello)
				ch.mu.Lock()
				ch.c = c
				ch.mu.Unlock()
				if ch.onHello != nil && hello.Version != "" {
					ch.onHello(hello.Version)
				}
				return nil
			}
			c.Close()
			if !client.IsConnError(err) {
				return fmt.Errorf("CTO channel: %w", err)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("CTO channel: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// call sends one request, and on a dropped connection reconnects and sends it
// once more.
func (ch *ctoChannel) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ch.mu.Lock()
	c := ch.c
	ch.mu.Unlock()
	if c != nil {
		res, err := c.Call(ctx, method, params)
		if err == nil || !client.IsConnError(err) {
			return res, err
		}
		c.Close()
	}
	if err := ch.connect(ctx); err != nil {
		return nil, err
	}
	ch.mu.Lock()
	c = ch.c
	ch.mu.Unlock()
	return c.Call(ctx, method, params)
}

func (ch *ctoChannel) close() {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.c != nil {
		ch.c.Close()
		ch.c = nil
	}
}
