package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
)

// A worker has no user, so no tool may wait for an answer. This runs the real
// OpenCode with a local fake model that calls one tool per prompt. The first
// case is the control: the allow-all rule alone, as v0.5.212 shipped it. Web
// search then opens a form that nobody can answer. The second case is the
// worker's real settings: the same tool calls finish, and no form is open.
// The model is local. The search itself may reach a free search provider (no
// key, no cost) when the machine is online, and fails when it is not: either
// way the model gets a result, which is what the test waits for.
func TestOpenCodeWorkerAsksNothingRealServer(t *testing.T) {
	if os.Getenv("AGENT_NET_TEST_REAL_OPENCODE") != "1" {
		t.Skip("set AGENT_NET_TEST_REAL_OPENCODE=1 to run the real OpenCode check")
	}
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("opencode is not on PATH")
	}
	t.Run("allow-all alone leaves web search waiting", func(t *testing.T) {
		s := startRealWorkerServer(t, bin, "")
		id := s.createSession(t, openCodeUnattendedPermissions())
		s.prompt(t, id, `CALL websearch {"query":"agent-net probe"}`)
		eventuallyDetail(t, "web search opens a form", s.detail(id), func() bool {
			forms := s.forms(t, id)
			return len(forms) == 1 && forms[0].Title == "Web Search" && forms[0].Kind == "websearch.provider"
		})
		if got := s.model.answered(); got != 0 {
			t.Fatalf("the model saw %d tool results, want none: the tool must still be waiting", got)
		}
		t.Logf("pending forms %+v, pending permission requests %s, tools %v", s.forms(t, id), s.permissions(t, id), s.toolStates(t, id))
	})
	t.Run("worker settings ask nothing", func(t *testing.T) {
		config, err := openCodeWorkerConfig("")
		if err != nil {
			t.Fatal(err)
		}
		s := startRealWorkerServer(t, bin, config)
		id := s.createSession(t, openCodeWorkerPermissions())
		for i, call := range []string{
			`CALL websearch {"query":"agent-net probe"}`,
			`CALL question {"questions":[{"question":"Which?","header":"Pick","options":[{"label":"a","description":"a"},{"label":"b","description":"b"}]}]}`,
			`CALL read {"path":` + strconv.Quote(filepath.Join(s.cwd, "opencode.json")) + `}`,
		} {
			s.prompt(t, id, call)
			eventuallyDetail(t, "call "+call[:strings.Index(call, " {")]+" finishes", s.detail(id), func() bool { return s.model.answered() == i+1 })
			if forms := s.forms(t, id); len(forms) != 0 {
				t.Fatalf("after %q a form waits for an answer: %+v", call, forms)
			}
			if pending := s.permissions(t, id); len(pending) != 0 {
				t.Fatalf("after %q a permission request waits: %s", call, pending)
			}
			t.Logf("%s: pending forms %d, pending permission requests %d, tools %v", call[:strings.Index(call, " {")], len(s.forms(t, id)), len(s.permissions(t, id)), s.toolStates(t, id))
		}
	})
}

// A worker that started on v0.5.212 holds only the allow-all rule. Its resume
// must add the deny, or its first question would wait.
func TestOpenCodeWorkerResumeAddsQuestionDenyRealServer(t *testing.T) {
	if os.Getenv("AGENT_NET_TEST_REAL_OPENCODE") != "1" {
		t.Skip("set AGENT_NET_TEST_REAL_OPENCODE=1 to run the real OpenCode check")
	}
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("opencode is not on PATH")
	}
	s := startRealWorkerServer(t, bin, "")
	id := s.createSession(t, openCodeUnattendedPermissions())
	routes, err := opencodeapi.Detect(strings.NewReader(""), "2.3")
	if err != nil {
		t.Fatal(err)
	}
	path, err := routes.Path(opencodeapi.GetSession, id)
	if err != nil {
		t.Fatal(err)
	}
	api := openCodeWorkerAPI(context.Background(), s.base, s.password)
	body, status, err := api(http.MethodGet, path, nil, "x-opencode-directory", s.cwd)
	if err != nil || status != http.StatusOK {
		t.Fatalf("get session = %d %v", status, err)
	}
	if err := ensureOpenCodePermissions(api, routes, id, s.cwd, body, openCodeWorkerPermissions()); err != nil {
		t.Fatal(err)
	}
	s.prompt(t, id, `CALL question {"questions":[{"question":"Which?","header":"Pick","options":[{"label":"a","description":"a"},{"label":"b","description":"b"}]}]}`)
	eventuallyDetail(t, "the question call finishes", s.detail(id), func() bool { return s.model.answered() == 1 })
	if forms := s.forms(t, id); len(forms) != 0 {
		t.Fatalf("a form waits for an answer: %+v", forms)
	}
	t.Logf("after the resume: pending forms 0, tools %v", s.toolStates(t, id))
}

type realWorkerServer struct {
	base, password, cwd string
	model               *chatProbeProvider
}

// startRealWorkerServer starts `opencode serve` in temporary folders, as the
// worker launch does: the config comes in OPENCODE_CONFIG_CONTENT.
func startRealWorkerServer(t *testing.T, bin, workerConfig string) *realWorkerServer {
	t.Helper()
	root := shortDir(t)
	env := os.Environ()
	for _, key := range []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(root, key)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		env = append(env, key+"="+dir)
	}
	cwd := filepath.Join(root, "worker")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "opencode.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := newChatProbeProvider(t)
	cfg := map[string]any{}
	if workerConfig != "" {
		if err := json.Unmarshal([]byte(workerConfig), &cfg); err != nil {
			t.Fatal(err)
		}
	}
	cfg["providers"] = map[string]any{"probe": map[string]any{
		"name": "Probe", "package": "@opencode/ai/providers/openai-compatible",
		"settings": map[string]any{"baseURL": model.srv.URL + "/v1", "apiKey": "not-a-key"},
		"models": map[string]any{"m": map[string]any{"name": "m", "type": "chat",
			"capabilities": map[string]any{"tools": true, "input": []string{"text"}, "output": []string{"text"},
				"temperature": true, "reasoning": map[string]any{"supported": false}},
			"limit": map[string]any{"context": 100000, "output": 8000}}},
	}}
	raw, _ := json.Marshal(cfg)
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	s := &realWorkerServer{base: fmt.Sprintf("http://127.0.0.1:%d", port), password: "probe-password", cwd: cwd, model: model}
	serve := exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	serve.Dir = cwd
	serve.Env = append(env, "OPENCODE_SERVER_PASSWORD="+s.password, "OPENCODE_CONFIG_CONTENT="+string(raw))
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() })
	eventually(t, "OpenCode service starts", func() bool {
		_, status, err := probeAPI(s.base, s.password, http.MethodGet, "/api/info", nil)
		return err == nil && status == http.StatusOK
	})
	eventually(t, "the fake model is loaded", func() bool {
		body, status, err := s.get("/api/model")
		return err == nil && status == http.StatusOK && strings.Contains(string(body), `"providerID":"probe"`)
	})
	return s
}

func (s *realWorkerServer) get(path string) ([]byte, int, error) {
	return s.call(http.MethodGet, path, nil)
}

func (s *realWorkerServer) call(method, path string, body any) ([]byte, int, error) {
	return probeAPI(s.base, s.password, method, path, body, "x-opencode-directory", s.cwd)
}

func (s *realWorkerServer) createSession(t *testing.T, rules []ctoPermission) string {
	t.Helper()
	body, status, err := s.call(http.MethodPost, "/api/session", map[string]any{
		"title": "worker probe", "permissions": rules, "model": map[string]string{"providerID": "probe", "id": "m"},
	})
	if err != nil || status/100 != 2 {
		t.Fatalf("create session = %d %v %s", status, err, body)
	}
	var created struct {
		Data struct {
			ID          string          `json:"id"`
			Permissions []ctoPermission `json:"permissions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Data.ID == "" || len(created.Data.Permissions) != len(rules) {
		t.Fatalf("created session = %s: %v", body, err)
	}
	return created.Data.ID
}

func (s *realWorkerServer) prompt(t *testing.T, id, text string) {
	t.Helper()
	if body, status, err := s.call(http.MethodPost, "/api/session/"+id+"/prompt", map[string]string{"text": text}); err != nil || status/100 != 2 {
		t.Fatalf("prompt = %d %v %s", status, err, body)
	}
}

type realForm struct {
	Title    string `json:"title"`
	Metadata struct {
		Kind string `json:"kind"`
	} `json:"metadata"`
	Kind string `json:"-"`
}

func (s *realWorkerServer) forms(t *testing.T, id string) []realForm {
	t.Helper()
	body, status, err := s.get("/api/session/" + id + "/form")
	if err != nil || status != http.StatusOK {
		t.Fatalf("list forms = %d %v %s", status, err, body)
	}
	var list struct {
		Data []realForm `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("forms %s: %v", body, err)
	}
	for i := range list.Data {
		list.Data[i].Kind = list.Data[i].Metadata.Kind
	}
	return list.Data
}

func (s *realWorkerServer) permissions(t *testing.T, id string) []json.RawMessage {
	t.Helper()
	body, status, err := s.get("/api/session/" + id + "/permission")
	if err != nil || status != http.StatusOK {
		t.Fatalf("list permissions = %d %v %s", status, err, body)
	}
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("permissions %s: %v", body, err)
	}
	return list.Data
}

// toolStates lists each tool call of the session as name:status, oldest first.
func (s *realWorkerServer) toolStates(t *testing.T, id string) []string {
	t.Helper()
	body, status, err := s.get("/api/session/" + id + "/message")
	if err != nil || status != http.StatusOK {
		t.Fatalf("list messages = %d %v %s", status, err, body)
	}
	var list struct {
		Data []struct {
			Content []struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				State struct {
					Status string `json:"status"`
				} `json:"state"`
			} `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("messages %s: %v", body, err)
	}
	var out []string
	for i := len(list.Data) - 1; i >= 0; i-- {
		for _, c := range list.Data[i].Content {
			if c.Type == "tool" {
				out = append(out, c.Name+":"+c.State.Status)
			}
		}
	}
	return out
}

// detail shows the session's messages when a wait times out.
func (s *realWorkerServer) detail(id string) func() string {
	return func() string {
		body, _, _ := s.get("/api/session/" + id + "/message")
		return "\n" + string(body)
	}
}

// chatProbeProvider is a fake model on the chat completions route. A prompt
// that starts with "CALL name {json}" makes it call that tool once. It answers
// the tool's result with a short text, and counts the results it received.
type chatProbeProvider struct {
	srv *httptest.Server
	mu  sync.Mutex
	got int
}

func newChatProbeProvider(t *testing.T) *chatProbeProvider {
	t.Helper()
	p := &chatProbeProvider{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		last := body.Messages[len(body.Messages)-1]
		chunk := func(delta map[string]any, finish any) {
			raw, _ := json.Marshal(map[string]any{"id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "m",
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
				"usage":   map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
			fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		defer fmt.Fprint(w, "data: [DONE]\n\n")
		if last.Role == "tool" {
			p.mu.Lock()
			p.got++
			p.mu.Unlock()
			chunk(map[string]any{"role": "assistant", "content": "probe answer"}, nil)
			chunk(map[string]any{}, "stop")
			return
		}
		text, _ := last.Content.(string)
		if parts, ok := last.Content.([]any); ok {
			for _, part := range parts {
				if m, ok := part.(map[string]any); ok {
					if s, ok := m["text"].(string); ok {
						text = s
					}
				}
			}
		}
		if rest, ok := strings.CutPrefix(text, "CALL "); ok {
			name, args, _ := strings.Cut(rest, " ")
			chunk(map[string]any{"role": "assistant", "tool_calls": []map[string]any{{"index": 0, "id": "call_1", "type": "function",
				"function": map[string]string{"name": name, "arguments": args}}}}, nil)
			chunk(map[string]any{}, "tool_calls")
			return
		}
		chunk(map[string]any{"role": "assistant", "content": "probe: send a CALL prompt"}, nil)
		chunk(map[string]any{}, "stop")
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// answered counts the tool results the model has received.
func (p *chatProbeProvider) answered() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.got
}
