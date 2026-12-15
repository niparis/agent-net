package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestCodexSharedRestartRealInstructions(t *testing.T) {
	bin := os.Getenv("AGENT_NET_TEST_REAL_CODEX")
	if bin == "" {
		t.Skip("set AGENT_NET_TEST_REAL_CODEX to run the real Codex check")
	}
	isolateCodexTest(t)
	home, codexHome := shortDir(t), shortDir(t)
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".data"))
	var mu sync.Mutex
	var requests []string
	model := &mockModel{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		model.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	config := fmt.Sprintf("model_provider = \"mock\"\nmodel = \"mock-model\"\n[model_providers.mock]\nname = \"mock\"\nbase_url = %q\nwire_api = \"responses\"\nrequires_openai_auth = false\n", server.URL+"/v1")
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	token := "test-token"
	tokenFile := filepath.Join(home, "token")
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "app-server", "--listen", "ws://"+addr, "--ws-auth", "capability-token", "--ws-token-file", tokenFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	var rpc *codexRPC
	var notesMu sync.Mutex
	completed := 0
	waitFor(t, "real Codex socket", 30*time.Second, func() bool {
		rpc, err = dialCodexWS(context.Background(), addr, token, "test", func() bool { return true }, func(method string, _ json.RawMessage) {
			if method == "turn/completed" {
				notesMu.Lock()
				completed++
				notesMu.Unlock()
			}
		}, nil)
		return err == nil
	})
	t.Cleanup(rpc.close)
	dir := t.TempDir()
	raw, err := rpc.call(context.Background(), "thread/start", map[string]any{"cwd": dir, "developerInstructions": "old instruction marker"})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Thread.ID == "" {
		t.Fatalf("thread/start: %s %v", raw, err)
	}
	thread := result.Thread.ID
	turn := func(text string) {
		t.Helper()
		if _, err := rpc.call(context.Background(), "turn/start", map[string]any{"threadId": thread, "input": []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}}); err != nil {
			t.Fatal(err)
		}
	}
	turn("first")
	waitFor(t, "first turn completed", 30*time.Second, func() bool { notesMu.Lock(); defer notesMu.Unlock(); return completed >= 1 })
	second, err := dialCodexWS(context.Background(), addr, token, "test", func() bool { return true }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	if _, err := second.call(context.Background(), "thread/resume", map[string]any{"threadId": thread, "cwd": dir, "developerInstructions": "Fresh unique instruction marker."}); err != nil {
		t.Fatal(err)
	}

	if _, err := second.call(context.Background(), "thread/inject_items", map[string]any{"threadId": thread, "items": []any{map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "Fresh unique instruction marker."}}}}}); err != nil {
		t.Fatal(err)
	}
	turn("second")
	waitFor(t, "second turn completed", 30*time.Second, func() bool { notesMu.Lock(); defer notesMu.Unlock(); return completed >= 2 })
	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 || !strings.Contains(requests[len(requests)-1], "Fresh unique instruction marker.") {
		t.Fatalf("fresh instructions missing from second model request (requests=%d)", len(requests))
	}
}
