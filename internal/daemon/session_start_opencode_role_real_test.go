package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
)

// The real OpenCode service uses a local fake model and a temporary home.
func TestOpenCodeRolePermissionsRealServer(t *testing.T) {
	bin := os.Getenv("AGENT_NET_TEST_REAL_OPENCODE")
	if bin == "" {
		t.Skip("set AGENT_NET_TEST_REAL_OPENCODE to 1 or a binary path")
	}
	if bin == "1" {
		var err error
		bin, err = exec.LookPath("opencode")
		if err != nil {
			t.Skip("opencode is not on PATH")
		}
	}
	root := shortDir(t)
	for _, key := range []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(root, key)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
	t.Setenv("SHELL", "/bin/sh")
	installRealOpenCodePlugin(t)
	for _, key := range []string{"AGENT_NET_WORKER", "AGENT_NET_CTO"} {
		t.Setenv(key, "")
	}
	t.Setenv("AGENT_NET_SOCKET", filepath.Join(root, "missing.sock"))
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	t.Setenv("OPENAI_API_KEY", "")
	provider := newCTOProbeProvider(t)
	cwd := filepath.Join(root, "role")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"provider":{"openai":{"options":{"baseURL":%q,"apiKey":"not-a-key"},"models":{"probe-model":{"name":"probe-model"}}}},"model":"openai/probe-model"}`, provider.srv.URL+"/v1")
	if err := os.WriteFile(filepath.Join(cwd, "opencode.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(cwd, ".env")
	if err := os.WriteFile(secret, []byte("FIXTURE=hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	const password = "probe-password"
	serve := exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	logPath := filepath.Join(root, "opencode.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		logFile.Close()
		if t.Failed() {
			data, _ := os.ReadFile(logPath)
			t.Logf("OpenCode log: %s", data)
		}
	})
	serve.Stdout, serve.Stderr = logFile, logFile
	serve.Dir = cwd
	serve.Env = append(os.Environ(), "OPENCODE_SERVER_PASSWORD="+password)
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	eventually(t, "OpenCode service starts", func() bool {
		_, status, err := probeAPI(base, password, http.MethodGet, "/api/info", nil)
		return err == nil && status == http.StatusOK
	})
	rules := []ctoPermission{{Action: "*", Resource: "*", Effect: "allow"}}
	body, status, err := probeAPI(base, password, http.MethodPost, "/api/session", map[string]any{
		"title": "role probe", "location": map[string]string{"directory": cwd},
		"model": map[string]string{"providerID": "openai", "id": "probe-model"}, "permissions": rules,
	})
	if err != nil || status/100 != 2 {
		t.Fatalf("create = %d %v %s", status, err, body)
	}
	var created struct {
		Data struct {
			ID          string          `json:"id"`
			Permissions []ctoPermission `json:"permissions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Data.ID == "" || len(created.Data.Permissions) != 1 || created.Data.Permissions[0] != rules[0] {
		t.Fatalf("created session = %s: %v", body, err)
	}
	firstID := created.Data.ID
	t.Cleanup(func() {
		if t.Failed() {
			body, _, _ := probeAPI(base, password, http.MethodGet, "/api/session/"+firstID+"/message", nil)
			t.Logf("OpenCode messages: %s", body)
		}
	})
	text := fmt.Sprintf(`CALL read {"path":%q}`, secret)
	if _, status, err := probeAPI(base, password, http.MethodPost, "/api/session/"+created.Data.ID+"/prompt", map[string]string{"text": text, "delivery": "queue"}); err != nil || status/100 != 2 {
		t.Fatalf("prompt = %d %v", status, err)
	}
	eventually(t, "role reads a protected file without a prompt", func() bool { return provider.count() > 0 })
	if pending, _, _ := probeAPI(base, password, http.MethodGet, "/api/session/"+created.Data.ID+"/permission", nil); strings.Contains(string(pending), `"id"`) {
		t.Fatalf("role has a pending permission: %s", pending)
	}
	t.Log("new role: protected file read returned, no permission request")
	markerFile := filepath.Join(cwd, "session-marker")
	shellArgs, _ := json.Marshal(map[string]string{"command": "printf '%s' \"$AGENT_NET_SESSION\" > " + shellQuote(markerFile), "description": "Record the session marker"})
	shellText := "CALL shell " + string(shellArgs)
	if _, status, err := probeAPI(base, password, http.MethodPost, "/api/session/"+created.Data.ID+"/prompt", map[string]string{"text": shellText, "delivery": "queue"}); err != nil || status/100 != 2 {
		t.Fatalf("shell prompt: %d %v", status, err)
	}
	eventually(t, "real shell inherits its session marker", func() bool { data, _ := os.ReadFile(markerFile); return string(data) == "opencode:"+created.Data.ID })
	t.Log("shared service: shell inherited its own session marker")

	old, status, err := probeAPI(base, password, http.MethodPost, "/api/session", map[string]any{
		"title": "adopted role probe", "location": map[string]string{"directory": cwd},
		"model": map[string]string{"providerID": "openai", "id": "probe-model"},
	})
	if err != nil || status/100 != 2 {
		t.Fatalf("create adopted session = %d %v %s", status, err, old)
	}
	if err := json.Unmarshal(old, &created); err != nil || created.Data.ID == "" {
		t.Fatalf("adopted session = %s: %v", old, err)
	}
	routes, err := opencodeapi.Detect(strings.NewReader(""), "2.3")
	if err != nil {
		t.Fatal(err)
	}
	api := openCodeWorkerAPI(context.Background(), base, password)
	if err := ensureOpenCodeUnattendedPermissions(api, routes, created.Data.ID, cwd, old); err != nil {
		t.Fatalf("adopted role permissions: %v", err)
	}
	before := provider.count()
	if _, status, err := probeAPI(base, password, http.MethodPost, "/api/session/"+created.Data.ID+"/prompt", map[string]string{"text": text, "delivery": "queue"}); err != nil || status/100 != 2 {
		t.Fatalf("adopted prompt = %d %v", status, err)
	}
	eventually(t, "adopted role reads a protected file without a prompt", func() bool { return provider.count() > before })
	t.Log("adopted role: permission rule stored, protected file read returned")
}

func probeAPI(base, password, method, path string, body any, headers ...string) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rd = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		return nil, 0, err
	}
	req.SetBasicAuth("opencode", password)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return out, resp.StatusCode, err
}

// ctoProbeProvider answers the OpenAI Responses API. A prompt "CALL <tool> <json>"
// makes one function call; the tool's output gets a text answer. count is how many
// tool outputs the model got back.
type ctoProbeProvider struct {
	srv *httptest.Server
	mu  sync.Mutex
	got int
}

func newCTOProbeProvider(t *testing.T) *ctoProbeProvider {
	t.Helper()
	p := &ctoProbeProvider{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Input []struct {
				Type    string          `json:"type"`
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) == 0 {
			t.Logf("probe request decode: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		last := body.Input[len(body.Input)-1]
		if last.Type == "function_call_output" {
			p.mu.Lock()
			p.got++
			p.mu.Unlock()
			writeProbeEvents(w, probeTextEvents("probe answer"))
			return
		}
		prompt := ""
		if json.Unmarshal(last.Content, &prompt) != nil {
			var content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(last.Content, &content) != nil {
				http.Error(w, "bad content", http.StatusBadRequest)
				return
			}
			for _, c := range content {
				if c.Type == "input_text" {
					prompt = c.Text
				}
			}
		}
		if rest, ok := strings.CutPrefix(prompt, "CALL "); ok {
			name, args, _ := strings.Cut(rest, " ")
			writeProbeEvents(w, probeCallEvents(name, args))
			return
		}
		writeProbeEvents(w, probeTextEvents("probe: send a CALL prompt"))
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *ctoProbeProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.got
}

// writeProbeEvents writes server-sent events, one per (name, data) pair.
func writeProbeEvents(w http.ResponseWriter, events []probeEvent) {
	for _, e := range events {
		raw, _ := json.Marshal(e.data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.name, raw)
	}
}

type probeEvent struct {
	name string
	data map[string]any
}

func probeTextEvents(text string) []probeEvent {
	item := map[string]any{"type": "message", "id": "msg_probe", "role": "assistant", "status": "completed",
		"content": []map[string]any{{"type": "output_text", "text": text, "annotations": []any{}}}}
	return []probeEvent{
		{"response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_probe", "object": "response", "status": "in_progress", "model": "probe-model", "output": []any{}}}},
		{"response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "message", "id": "msg_probe", "role": "assistant", "status": "in_progress", "content": []any{}}}},
		{"response.content_part.added", map[string]any{"type": "response.content_part.added", "item_id": "msg_probe", "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}},
		{"response.output_text.delta", map[string]any{"type": "response.output_text.delta", "item_id": "msg_probe", "output_index": 0, "content_index": 0, "delta": text}},
		{"response.output_text.done", map[string]any{"type": "response.output_text.done", "item_id": "msg_probe", "output_index": 0, "content_index": 0, "text": text}},
		{"response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item}},
		{"response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_probe", "object": "response", "status": "completed", "model": "probe-model", "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}}},
	}
}

func probeCallEvents(name, args string) []probeEvent {
	item := map[string]any{"type": "function_call", "id": "fc_probe", "call_id": "call_probe", "name": name, "arguments": args, "status": "completed"}
	return []probeEvent{
		{"response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_probe", "object": "response", "status": "in_progress", "model": "probe-model", "output": []any{}}}},
		{"response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "id": "fc_probe", "call_id": "call_probe", "name": name, "arguments": "", "status": "in_progress"}}},
		{"response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "item_id": "fc_probe", "output_index": 0, "delta": args}},
		{"response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "item_id": "fc_probe", "output_index": 0, "arguments": args}},
		{"response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item}},
		{"response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_probe", "object": "response", "status": "completed", "model": "probe-model", "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}}},
	}
}
