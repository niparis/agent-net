package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func ctoOpTestSession(t *testing.T, result json.RawMessage, calls *[]map[string]any, mu *sync.Mutex) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := NewCTO(func(_ context.Context, method string, params any) (json.RawMessage, error) {
		if mu != nil {
			mu.Lock()
			raw, _ := json.Marshal(params)
			var args map[string]any
			_ = json.Unmarshal(raw, &args)
			*calls = append(*calls, map[string]any{"method": method, "args": args})
			mu.Unlock()
		}
		return result, nil
	}, "test")
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestCTOOpToolsAreListed(t *testing.T) {
	list, err := ctoTestSession(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]*mcp.Tool{}
	for _, tool := range list.Tools {
		found[tool.Name] = tool
	}
	for _, name := range []string{"cto_ops_list", "cto_op"} {
		tool := found[name]
		if tool == nil {
			t.Fatalf("missing %s", name)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Errorf("%s has no description", name)
		}
		props, _ := ctoToolSchema(t, tool)
		if name == "cto_op" {
			if props["method"] == nil || props["args"] == nil {
				t.Errorf("cto_op schema: %v", props)
			}
		}
		if name == "cto_ops_list" && props["filter"] == nil {
			t.Errorf("cto_ops_list schema: %v", props)
		}
	}
}

func TestCTOOpBadArgumentsReturnSchemaAndRunNothing(t *testing.T) {
	var mu sync.Mutex
	var calls []map[string]any
	cs := ctoOpTestSession(t, json.RawMessage(`{"ok":true}`), &calls, &mu)
	for _, tc := range []struct {
		name, args string
		want       []string
	}{
		{"permission_apply without owner words", `{"method":"permission_apply","args":{"rules":["Bash(make:*)"],"targets":["demo"]}}`, []string{"owner_words", "Schema:", "Example:"}},
		{"bar_edit without a project", `{"method":"bar_edit","args":{"add":["Performance first."]}}`, []string{"project", "Schema:", "Example:"}},
		{"unknown argument", `{"method":"chief_set","args":{"bogus":true}}`, []string{"bogus", "Schema:", "Example:"}},
		{"unknown op", `{"method":"no_such_op","args":{}}`, []string{"no_such_op", "cto_ops_list"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "cto_op", Arguments: json.RawMessage(tc.args)})
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || len(res.Content) == 0 {
				t.Fatalf("expected a tool error: %+v", res)
			}
			text := res.Content[0].(*mcp.TextContent).Text
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("error %q lacks %q", text, want)
				}
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 0 {
		t.Fatalf("a bad cto_op reached the daemon: %+v", calls)
	}
}

func TestCTOOpForwardsOneCallToTheDaemon(t *testing.T) {
	var mu sync.Mutex
	var calls []map[string]any
	cs := ctoOpTestSession(t, json.RawMessage(`{"state":"completed"}`), &calls, &mu)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "cto_op", Arguments: map[string]any{"method": "hidden_get", "args": map[string]any{}}})
	if err != nil || res.IsError {
		t.Fatalf("cto_op: %+v %v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0]["method"] != "cto_op" {
		t.Fatalf("daemon calls: %+v", calls)
	}
	args, _ := calls[0]["args"].(map[string]any)
	if args["method"] != "hidden_get" {
		t.Fatalf("cto_op args: %+v", args)
	}
}

func TestCTOOpsListForwardsFilter(t *testing.T) {
	var mu sync.Mutex
	var calls []map[string]any
	cs := ctoOpTestSession(t, json.RawMessage(`{"count":1,"groups":[]}`), &calls, &mu)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "cto_ops_list", Arguments: map[string]any{"filter": "backup"}})
	if err != nil || res.IsError {
		t.Fatalf("cto_ops_list: %+v %v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0]["method"] != "cto_ops_list" {
		t.Fatalf("daemon calls: %+v", calls)
	}
	args, _ := calls[0]["args"].(map[string]any)
	if args["filter"] != "backup" {
		t.Fatalf("filter: %+v", args)
	}
}

// The CTO's chief_set schema lists the model fields and clear, and refuses an
// argument it does not have before any call is made.
func TestCTOOpChiefSetSchemaIsStrict(t *testing.T) {
	op, ok := CTOOpByName("chief_set")
	if !ok {
		t.Fatal("no chief_set op")
	}
	props, _ := op.Schema["properties"].(map[string]any)
	for _, name := range []string{"session_id", "clear", "harness", "provider", "model", "effort"} {
		if _, ok := props[name]; !ok {
			t.Errorf("chief_set schema lacks %q: %v", name, op.Schema)
		}
	}
	if err := ValidateCTOOpArgs(op, json.RawMessage(op.Example)); err != nil {
		t.Fatalf("the chief_set example does not validate: %v", err)
	}
	if err := ValidateCTOOpArgs(op, json.RawMessage(`{"foo":1}`)); err == nil || !strings.Contains(err.Error(), "foo") {
		t.Fatalf("err = %v, want chief_set to refuse foo by name", err)
	}
}

// The CTO applies a permission on the owner's chat words. The op's schema asks
// for owner_words, so a call without them returns the schema and runs nothing.
func TestCTOOpPermissionApplyNeedsOwnerWords(t *testing.T) {
	op, ok := CTOOpByName("permission_apply")
	if !ok {
		t.Fatal("permission_apply is not a cto_op")
	}
	if err := ValidateCTOOpArgs(op, json.RawMessage(op.Example)); err != nil {
		t.Fatalf("the permission_apply example does not validate: %v", err)
	}
	for _, args := range []string{`{"rules":["Bash(gh pr merge:*)"],"targets":["demo"]}`, `{"id":"pp_1","owner_words":"yes"}`, `{"rules":["Bash(x)"],"targets":["demo"],"owner_words":"yes","bogus":1}`} {
		if err := ValidateCTOOpArgs(op, json.RawMessage(args)); err == nil {
			t.Errorf("permission_apply %s validated", args)
		}
	}
}

// The owner answers that lost their Desk path (decision 0196) are ops
// with strict schemas and an owner_words quote.
func TestCTOOpOwnerAnswersNeedOwnerWords(t *testing.T) {
	cases := []struct {
		name string
		args []string
		good string
	}{
		{"delivery_owner_answer", []string{
			`{"change":"ch_1","step":"approve","for":"merge","commit":"0123456789012345678901234567890123456789","result":"pass"}`,
			`{"change":"ch_1","step":"approve","for":"merge","result":"pass","owner_words":"go"}`,
			`{"change":"ch_1","step":"approve","for":"merge","commit":"0123456789012345678901234567890123456789","result":"pass","owner_words":"go","bogus":1}`},
			`{"change":"ch_1","step":"approve","for":"merge","commit":"0123456789012345678901234567890123456789","result":"pass","owner_words":"go on"}`},
		{"loop_resume", []string{`{"node":"demo"}`, `{"node":"demo","owner_words":"resume","bogus":1}`},
			`{"node":"demo","owner_words":"resume it"}`},
	}
	for _, tc := range cases {
		op, ok := CTOOpByName(tc.name)
		if !ok {
			t.Fatalf("%s is not a cto_op", tc.name)
		}
		if err := ValidateCTOOpArgs(op, json.RawMessage(op.Example)); err != nil {
			t.Errorf("%s example does not validate: %v", tc.name, err)
		}
		if err := ValidateCTOOpArgs(op, json.RawMessage(tc.good)); err != nil {
			t.Errorf("%s good args: %v", tc.name, err)
		}
		for _, args := range tc.args {
			if err := ValidateCTOOpArgs(op, json.RawMessage(args)); err == nil {
				t.Errorf("%s %s validated", tc.name, args)
			}
		}
	}
}

func TestCTOOwnerItemsFindListsLearned(t *testing.T) {
	list, err := ctoTestSession(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "cto_owner_items_find" {
			continue
		}
		props, _ := ctoToolSchema(t, tool)
		got := strings.Join(enumStrings(props["kind"]["enum"]), " ")
		for _, want := range []string{"all", "held"} {
			if !strings.Contains(got, want) {
				t.Errorf("cto_owner_items_find kind enum = %q, want %s", got, want)
			}
		}
		return
	}
	t.Fatal("cto_owner_items_find is not listed")
}
