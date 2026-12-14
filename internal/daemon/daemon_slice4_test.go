package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type slice4Args struct {
	Name string `json:"name"`
}

func TestSlice4WithOptionalJSON(t *testing.T) {
	ctx := context.Background()
	var got slice4Args
	fn := func(_ context.Context, p slice4Args) (string, error) {
		got = p
		return "ran", nil
	}
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null")} {
		got = slice4Args{Name: "stale"}
		res, err := withOptionalJSON(ctx, raw, "bad params", fn)
		if err != nil || res != "ran" || got.Name != "" {
			t.Fatalf("raw %q: got res=%v err=%v name=%q; want the zero value passed on", raw, res, err, got.Name)
		}
	}
	got = slice4Args{}
	if _, err := withOptionalJSON(ctx, json.RawMessage(`{"name":`), "bad params", fn); err == nil || err.Error() != "bad params" || got.Name != "" {
		t.Fatalf("bad params: got err=%v name=%q; want \"bad params\" and no call", err, got.Name)
	}
	if _, err := callOptionalJSON[slice4Args](ctx, &Daemon{}, "query.test", json.RawMessage(`{"name":`), "bad params"); err == nil || err.Error() != "bad params" {
		t.Fatalf("callOptionalJSON bad params: got err=%v; want \"bad params\" before any gateway call", err)
	}
}

func TestSlice4WithCTOArgsAndPtr(t *testing.T) {
	ctx := context.Background()
	var got slice4Args
	byValue := func(_ context.Context, p slice4Args) (string, error) {
		got = p
		return "value", nil
	}
	res, err := withCTOArgs(ctx, "rename", json.RawMessage(`{"name":"a"}`), byValue, "name")
	if err != nil || res != "value" || got.Name != "a" {
		t.Fatalf("good args: got res=%v err=%v name=%q", res, err, got.Name)
	}
	got = slice4Args{}
	if _, err := withCTOArgs(ctx, "rename", json.RawMessage(`{"nope":1}`), byValue); err == nil || !strings.HasPrefix(err.Error(), "bad rename arguments") || got.Name != "" {
		t.Fatalf("unknown field: got err=%v; want a refusal before the handler runs", err)
	}
	if _, err := withCTOArgs(ctx, "rename", json.RawMessage(`{}`), byValue, "name"); err == nil || err.Error() != "rename needs name" {
		t.Fatalf("missing required field: got err=%v; want \"rename needs name\"", err)
	}
	var seen *slice4Args
	byPointer := func(_ context.Context, p *slice4Args) (string, error) {
		seen = p
		return "pointer", nil
	}
	res, err = withCTOArgsPtr(ctx, "rename", json.RawMessage(`{"name":"b"}`), byPointer)
	if err != nil || res != "pointer" || seen == nil || seen.Name != "b" {
		t.Fatalf("pointer handler: got res=%v err=%v seen=%+v", res, err, seen)
	}
}

func TestSlice4WithJSONAndErr(t *testing.T) {
	ctx := context.Background()
	called := false
	fn := func(_ context.Context, p slice4Args) (string, error) {
		called = true
		return p.Name, nil
	}
	res, err := withJSON(ctx, []byte(`{"name":"c","extra":1}`), fn)
	if err != nil || res != "c" || !called {
		t.Fatalf("good body: got res=%v err=%v called=%t; want the decoded name and unknown fields ignored", res, err, called)
	}
	called = false
	if _, err := withJSON(ctx, []byte(`{"name":`), fn); err == nil || called {
		t.Fatalf("bad body: got err=%v called=%t; want the decode error and no call", err, called)
	}
	errFn := func(_ context.Context, p slice4Args) error {
		called = true
		if p.Name == "" {
			return errors.New("no name")
		}
		return nil
	}
	called = false
	if err := withJSONErr(ctx, []byte(`{}`), errFn); err == nil || err.Error() != "no name" || !called {
		t.Fatalf("handler error: got err=%v called=%t; want the handler's error", err, called)
	}
	called = false
	if err := withJSONErr(ctx, []byte(`[]`), errFn); err == nil || called {
		t.Fatalf("array body: got err=%v called=%t; want the decode error and no call", err, called)
	}
}

func TestSlice4MCPHelloLogAlias(t *testing.T) {
	var h mcpHelloLog
	p := &h
	var _ *pluginHelloLog = p
	if !p.changed("claude s1", "refused") {
		t.Fatal("first refusal: want it logged")
	}
	if p.changed("claude s1", "refused") {
		t.Fatal("same refusal again: want it suppressed")
	}
	p.forget("claude s1")
	if !p.changed("claude s1", "refused") {
		t.Fatal("refusal after a success: want it logged again")
	}
}

func TestSlice4MergerDispatchBadJSON(t *testing.T) {
	lc := &localConn{d: &Daemon{}}
	for _, method := range []string{"merger_restore", "merger_get"} {
		_, _, err := lc.dispatchOwner(context.Background(), method, json.RawMessage(`[1]`))
		if want := "bad " + method + " arguments"; err == nil || err.Error() != want {
			t.Fatalf("%s: got err=%v; want %q", method, err, want)
		}
	}
}
