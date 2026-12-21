package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

// The fake `opencode serve` of the worker tests. The test binary runs it when
// it is started as `<binary> serve ...` with OPENCODE_SERVER_PASSWORD set. It
// does what the real one does for a worker:
//
//   - an HTTP server with basic auth: GET /api/info, POST /api/session;
//   - the agent-net plugin: once a session is created it says hello on the
//     daemon socket as an opencode session, and answers every message it
//     gets with a reply, like a model that uses agent_message_reply;
//   - a child process in its process group, to prove that the group is killed.
//
// It writes fake-opencode.json in its working folder (the project): the
// arguments, the working folder and the environment it saw. Behaviour is
// chosen by the message body ("FAKE:..." commands) and by these variables:
//
//	FAKE_OC_NOPLUGIN=1     never register a session (the plugin is missing)
//	FAKE_OC_PLUGIN_STEPS=<text>  the plugin wrote these steps to its progress file and never said hello
//	FAKE_OC_LOG=<text>     OpenCode's own log, written under the data folder when the project loads
//	FAKE_OC_EXIT=1         exit at once
//	FAKE_OC_AUTH_FAIL=<export|import>  that credential command fails
//	FAKE_OC_IGNORE_TERM=1  ignore SIGTERM
//	FAKE_OC_WRONG_SESSION=1  say hello with another session ID than the API gave
//	FAKE_OC_REQUIRE_LOCATION=1  reload the plugin context before reconnecting
//	FAKE_OC_LOCATION_DELAY=<duration>  hold GET /api/location for this long
//	FAKE_OC_LOCATION_EXIT=1  exit when GET /api/location arrives

// fakeOCFailed is set when the fake gets a message with FAKE:modelfail: the
// session then reports a failed run, as OpenCode 2.2 does when the provider
// refuses (outcome "failed", and an idle entry with the error in the messages).
var fakeOCFailed atomic.Bool
var fakeOCLocalFailed atomic.Bool

// fakeOCSessionModel is the "provider/model" of the session the daemon
// created. FAKE:unavailable-first=<file> fails the run as OpenCode does when
// it cannot use its model, in the first worker that creates <file>: the start
// that follows on another model runs. The failed model is in fakeOCUnavailable.
var fakeOCSessionModel, fakeOCUnavailable atomic.Value

// fakeOCAnswer is the reply the fake gives a prompt that asks for one.
const fakeOCAnswer = "Promise: finish the migration plan."

// fakeOCCreated is the created time of a stored message, for the order the
// real messages endpoint applies.
func fakeOCCreated(item map[string]any) float64 {
	t, _ := item["time"].(map[string]any)
	created, _ := t["created"].(float64)
	return created
}

// fakeOCKey is a throwaway key for the redaction tests. It is split so the
// file holds no key-shaped literal.
const fakeOCKey = "sk-" + "abcdefghijklmnopqrstuvwxyz123456"

const fakeOCError = "AI.Error: Upstream request failed: Insufficient account funds. api_key=" + fakeOCKey + "\nadd funds"

type fakeOCRecord struct {
	Args        []string          `json:"args"`
	Cwd         string            `json:"cwd"`
	Env         map[string]string `json:"env"`
	Pid         int               `json:"pid"`
	Pgid        int               `json:"pgid"`
	ChildPid    int               `json:"child_pid"`
	SessionID   string            `json:"session_id"`
	SessionBody map[string]any    `json:"session_body"`
	AgentCalls  int               `json:"agent_calls"`
	ModelCalls  int               `json:"model_calls"`
	LocationDir string            `json:"location_dir"`
	Turns       []string          `json:"turns"`
}

func runFakeOpenCode() {
	if os.Getenv("FAKE_OC_EXIT") != "" {
		os.Exit(3)
	}
	if os.Getenv("FAKE_OC_IGNORE_TERM") != "" {
		signal.Ignore(syscall.SIGTERM)
	}
	fakeRegister()
	cwd, _ := os.Getwd()
	dir := fakeHarnessDir(cwd, "XDG_DATA_HOME")
	rec := fakeOCRecord{Args: os.Args[1:], Cwd: cwd, Pid: os.Getpid(), Env: map[string]string{}}
	rec.Pgid, _ = syscall.Getpgid(0)
	for _, k := range []string{"AGENT_NET_CTO", "AGENT_NET_WORKER", "AGENT_NET_WORKER_SESSION_FILE", "AGENT_NET_WORKER_STEPS_FILE", "AGENT_NET_SOCKET", "XDG_STATE_HOME", "XDG_DATA_HOME", "OPENCODE_SERVER_PASSWORD", "OPENCODE_CONFIG_CONTENT", "PATH"} {
		rec.Env[k] = os.Getenv(k)
	}
	child := exec.Command("sleep", "600")
	if outside := os.Getenv("FAKE_OC_SEPARATE_CHILD_DIR"); outside != "" {
		child = exec.Command("sh", "-c", `trap '' TERM; : > "$1"; exec sleep 600`, "fake-worker-child", filepath.Join(outside, "ready"))
		child.Dir = outside
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if child.Start() == nil {
		rec.ChildPid = child.Process.Pid
		go child.Wait()
	}
	var mu sync.Mutex
	var location atomic.Int64
	var pluginOnce sync.Once
	write := func() {
		mu.Lock()
		defer mu.Unlock()
		b, _ := json.Marshal(rec)
		os.WriteFile(filepath.Join(dir, "fake-opencode.json"), b, 0o644)
	}
	write()

	var host, port string = "127.0.0.1", ""
	for i, a := range os.Args {
		switch a {
		case "--hostname":
			host = os.Args[i+1]
		case "--port":
			port = os.Args[i+1]
		}
	}
	auth := func(r *http.Request) bool {
		u, p, ok := r.BasicAuth()
		return ok && u == "opencode" && p == os.Getenv("OPENCODE_SERVER_PASSWORD")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/session/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		if err := os.Remove(filepath.Join(os.Getenv("XDG_DATA_HOME"), r.PathValue("id"))); err != nil && !os.IsNotExist(err) {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		fmt.Fprint(w, `{"version":"2.2.1"}`)
	})
	mux.HandleFunc("GET /api/model", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		fmt.Fprint(w, `{"data":[{"providerID":"fake","id":"m1","modelID":"m1","limit":{"context":1000000}}]}`)
	})
	// OpenCode loads the plugin when a client first uses the project folder.
	mux.HandleFunc("GET /api/location", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		if os.Getenv("FAKE_OC_LOCATION_EXIT") != "" {
			os.Exit(3)
		}
		mu.Lock()
		rec.LocationDir = r.Header.Get("x-opencode-directory")
		id := rec.SessionID
		mu.Unlock()
		// A resumed server has no POST /api/session: the daemon writes the
		// existing session ID to the file the plugin reads.
		if id == "" {
			if raw, err := os.ReadFile(os.Getenv("AGENT_NET_WORKER_SESSION_FILE")); err == nil {
				id = strings.TrimSpace(string(raw))
				mu.Lock()
				rec.SessionID = id
				mu.Unlock()
			}
		}
		write()
		if steps := os.Getenv("FAKE_OC_PLUGIN_STEPS"); steps != "" {
			// The real plugin writes its steps to the file the daemon names.
			os.WriteFile(os.Getenv("AGENT_NET_WORKER_STEPS_FILE"), []byte(steps), 0o600)
		}
		if logText := os.Getenv("FAKE_OC_LOG"); logText != "" {
			logDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode", "log")
			os.MkdirAll(logDir, 0o700)
			os.WriteFile(filepath.Join(logDir, "opencode.log"), []byte(logText), 0o600)
		}
		if id != "" && os.Getenv("FAKE_OC_NOPLUGIN") == "" && os.Getenv("FAKE_OC_PLUGIN_STEPS") == "" && os.Getenv("AGENT_NET_CTO") != "1" {
			hello := id
			if os.Getenv("FAKE_OC_WRONG_SESSION") != "" {
				hello = "ses_other"
			}
			location.Add(1)
			pluginOnce.Do(func() {
				go fakeOCPluginTracked("opencode", hello, cwd, &location, func(text string) {
					body, _ := json.Marshal(map[string]string{"text": text, "delivery": "queue"})
					req, err := http.NewRequest("POST", "http://"+net.JoinHostPort(host, port)+"/api/session/"+id+"/prompt", strings.NewReader(string(body)))
					if err != nil {
						return
					}
					req.SetBasicAuth("opencode", os.Getenv("OPENCODE_SERVER_PASSWORD"))
					resp, err := http.DefaultClient.Do(req)
					if err == nil {
						resp.Body.Close()
					}
				})
			})
		}
		if raw := os.Getenv("FAKE_OC_LOCATION_DELAY"); raw != "" {
			if delay, err := time.ParseDuration(raw); err == nil {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
		}
		fmt.Fprint(w, `{"data":{}}`)
	})
	mux.HandleFunc("GET /api/session/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		if path := os.Getenv("FAKE_OC_EXIT_ON_STATS_FILE"); path != "" {
			if _, err := os.Stat(path); err == nil {
				os.Exit(0)
			}
		}
		if fakeOCFailed.Load() || fakeOCLocalFailed.Load() || fakeOCUnavailable.Load() != nil {
			fmt.Fprint(w, `{"data":{"outcome":"failed","cost":0,"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"model":{"providerID":"fake","id":"m1"}}}`)
			return
		}
		mu.Lock()
		model, agent, permissions := rec.SessionBody["model"], rec.SessionBody["agent"], rec.SessionBody["permissions"]
		mu.Unlock()
		if model == nil {
			model = map[string]string{"providerID": "fake", "id": "m1"}
		}
		data := map[string]any{"cost": 0.0123, "tokens": map[string]any{"input": 1200, "output": 340, "reasoning": 0, "cache": map[string]any{"read": 0, "write": 0}}, "model": model, "agent": agent}
		if permissions != nil {
			data["permissions"] = permissions
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	mux.HandleFunc("PATCH /api/session/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		mu.Lock()
		if rec.SessionBody == nil {
			rec.SessionBody = map[string]any{}
		}
		for k, v := range body {
			rec.SessionBody[k] = v
		}
		rec.SessionID = r.PathValue("id")
		mu.Unlock()
		write()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/session/active", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		id := ""
		if raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active")); err == nil {
			id = strings.TrimSpace(string(raw))
		}
		if id == "" {
			fmt.Fprint(w, `{"data":{}}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{id: map[string]any{"type": "running"}}})
	})
	fakeOpenCodeCapabilities(mux, os.Getenv("FAKE_OC_OLD_ROUTES") != "", auth, func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		path := filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+r.PathValue("id")+".json")
		mu.Lock()
		defer mu.Unlock()
		if _, err := os.Stat(path); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"interrupted":true}`)
	})
	mux.HandleFunc("POST /api/session/{id}/compact", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		var body struct {
			ID       string `json:"id"`
			Delivery string `json:"delivery"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if body.Delivery != "" && body.Delivery != "steer" && body.Delivery != "queue" {
			http.Error(w, "bad delivery", 400)
			return
		}
		path := filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+r.PathValue("id")+".json")
		mu.Lock()
		defer mu.Unlock()
		raw, err := os.ReadFile(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		var items []map[string]any
		if json.Unmarshal(raw, &items) != nil {
			http.Error(w, "bad session", 500)
			return
		}
		now := time.Now().UnixMilli()
		items = append([]map[string]any{{"id": "msg_cmp_" + protocol.NewToken(), "type": "compaction", "status": "completed",
			"reason": "manual", "summary": "summary", "time": map[string]any{"created": now}}}, items...)
		raw, _ = json.Marshal(items)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		record := map[string]any{"session_id": r.PathValue("id"), "delivery": body.Delivery, "at": now}
		recPath := filepath.Join(cwd, "fake-compact.json")
		var calls []map[string]any
		if b, err := os.ReadFile(recPath); err == nil {
			json.Unmarshal(b, &calls)
		}
		calls = append(calls, record)
		b, _ := json.Marshal(calls)
		os.WriteFile(recPath, b, 0o644)
		delivery := body.Delivery
		if delivery == "" {
			delivery = "steer"
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"id": "msg_cmp_" + protocol.NewToken(), "sessionID": r.PathValue("id"),
			"time": map[string]any{"created": now}, "type": "compaction", "payload": map[string]any{},
			"delivery": delivery,
		}})
	})
	mux.HandleFunc("GET /api/session/{id}/message", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		if fakeReadsHang() {
			<-r.Context().Done()
			return
		}
		if os.Getenv("AGENT_NET_CTO") == "1" {
			mu.Lock()
			defer mu.Unlock()
			data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+r.PathValue("id")+".json"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			var items []map[string]any
			if json.Unmarshal(data, &items) != nil {
				http.Error(w, "bad session", 500)
				return
			}
			if typ := r.URL.Query().Get("type"); typ != "" {
				filtered := items[:0]
				for _, item := range items {
					if item["type"] == typ {
						filtered = append(filtered, item)
					}
				}
				items = filtered
			}
			if r.URL.Query().Get("order") == "asc" || r.URL.Query().Get("cursor") != "" {
				sort.SliceStable(items, func(i, j int) bool {
					return fakeOCCreated(items[i]) < fakeOCCreated(items[j])
				})
			}
			start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
			if start > len(items) {
				http.Error(w, "invalid cursor", 400)
				return
			}
			limit := 2
			if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
				limit = n
			}
			end := start + limit
			if end > len(items) {
				end = len(items)
			}
			next := ""
			if end < len(items) {
				next = strconv.Itoa(end)
			}
			json.NewEncoder(w).Encode(map[string]any{"data": items[start:end], "cursor": map[string]any{"next": next}})
			return
		}
		items := []map[string]any{
			{"id": "msg_assistant", "type": "assistant", "content": []map[string]any{{"type": "text", "text": "finished without hand-back"}}, "tokens": map[string]any{
				"input": 80000, "output": 2000, "reasoning": 0, "cache": map[string]any{"read": 3000, "write": 1000},
			}},
			{"id": "msg_user", "type": "user", "text": "task"},
			{"id": "msg_old", "type": "assistant", "tokens": map[string]any{
				"input": 100, "output": 0, "reasoning": 0, "cache": map[string]any{"read": 0, "write": 0},
			}},
		}
		if fakeOCFailed.Load() || fakeOCLocalFailed.Load() || fakeOCUnavailable.Load() != nil {
			typ, message := "provider.upstream", fakeOCError
			if fakeOCLocalFailed.Load() {
				typ, message = "effect/sql/SqlError", "Failed to execute statement"
			}
			if m := fakeOCUnavailable.Load(); m != nil {
				typ, message = "provider.model", "Model unavailable: "+m.(string)
			}
			items = append([]map[string]any{{"id": "msg_idle", "type": "idle", "outcome": "failed",
				"error": map[string]any{"type": typ, "message": message}}}, items...)
		}
		if typ := r.URL.Query().Get("type"); typ != "" {
			filtered := items[:0]
			for _, item := range items {
				if item["type"] == typ {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}
		if r.URL.Query().Get("order") == "asc" {
			for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
				items[i], items[j] = items[j], items[i]
			}
		}
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n < len(items) {
			items = items[:n]
		}
		json.NewEncoder(w).Encode(map[string]any{"data": items, "cursor": map[string]any{}})
	})
	mux.HandleFunc("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, `{"_tag":"UnauthorizedError"}`, 401)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		id := "ses_fake_" + strconv.Itoa(os.Getpid())
		if os.Getenv("AGENT_NET_CTO") == "1" {
			id = "ses_" + protocol.NewToken()
			if err := os.MkdirAll(os.Getenv("XDG_DATA_HOME"), 0o700); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if err := os.WriteFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+id+".json"), []byte("[]"), 0o600); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		if m, ok := body["model"].(map[string]any); ok {
			fakeOCSessionModel.Store(fmt.Sprint(m["providerID"]) + "/" + fmt.Sprint(m["id"]))
		}
		mu.Lock()
		rec.SessionID, rec.SessionBody = id, body
		mu.Unlock()
		write()
		if permissions, ok := body["permissions"]; ok {
			encoded, _ := json.Marshal(permissions)
			fmt.Fprintf(w, `{"data":{"id":%q,"permissions":%s}}`, id, encoded)
			return
		}
		fmt.Fprintf(w, `{"data":{"id":%q}}`, id)
	})
	mux.HandleFunc("POST /api/session/{id}/agent", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var p struct {
			Agent string `json:"agent"`
		}
		if json.NewDecoder(r.Body).Decode(&p) != nil || p.Agent == "" {
			http.Error(w, "bad agent", 400)
			return
		}
		if _, err := os.Stat(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+r.PathValue("id")+".json")); err != nil {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		if rec.SessionBody == nil {
			rec.SessionBody = map[string]any{}
		}
		rec.SessionBody["agent"] = p.Agent
		rec.AgentCalls++
		rec.SessionID = r.PathValue("id")
		mu.Unlock()
		write()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/session/{id}/model", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var body struct {
			Model map[string]any `json:"model"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model["providerID"] == nil || body.Model["id"] == nil {
			http.Error(w, "invalid model", 400)
			return
		}
		if _, err := os.Stat(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+r.PathValue("id")+".json")); err != nil {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		if rec.SessionBody == nil {
			rec.SessionBody = map[string]any{}
		}
		rec.SessionBody["model"] = body.Model
		rec.ModelCalls++
		rec.SessionID = r.PathValue("id")
		mu.Unlock()
		write()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/session/{id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var prompt struct {
			Text     string `json:"text"`
			Delivery string `json:"delivery"`
		}
		if json.NewDecoder(r.Body).Decode(&prompt) != nil || prompt.Text == "" {
			http.Error(w, "invalid prompt", 400)
			return
		}
		mu.Lock()
		rec.SessionID = r.PathValue("id")
		rec.Turns = append(rec.Turns, prompt.Text)
		mu.Unlock()
		write()
		mu.Lock()
		defer mu.Unlock()
		path := filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-session-"+r.PathValue("id")+".json")
		raw, err := os.ReadFile(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		var items []map[string]any
		if json.Unmarshal(raw, &items) != nil {
			http.Error(w, "bad session", 500)
			return
		}
		// A first turn starts with the start block, so the commands are read from the owner's text.
		owner := ownerTextOf(prompt.Text)
		item := map[string]any{"id": "msg_" + protocol.NewToken(), "type": "user", "text": prompt.Text, "time": map[string]any{"created": time.Now().UnixMilli()}}
		if !strings.HasPrefix(owner, "FAKE:drop") {
			items = append([]map[string]any{item}, items...)
		}
		if strings.HasPrefix(owner, "FAKE:answer") {
			// The fake answers as a model would, in the OpenCode message form.
			answer := map[string]any{"id": "msg_" + protocol.NewToken(), "type": "assistant", "content": []map[string]any{{"type": "text", "text": fakeOCAnswer}}, "time": map[string]any{"created": time.Now().UnixMilli()}}
			items = append([]map[string]any{answer}, items...)
		}
		// FAKE:ctofail is matched at the end: a first-turn prompt starts with the start block.
		if strings.HasSuffix(prompt.Text, "FAKE:ctofail") {
			items = append([]map[string]any{{"id": "msg_" + protocol.NewToken(), "type": "idle", "outcome": "failed", "time": map[string]any{"created": time.Now().UnixMilli()}, "error": map[string]any{"message": "unknown model"}}}, items...)
		}
		raw, _ = json.Marshal(items)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": item})
	})
	var ctoMu sync.Mutex
	var ctoSession *mcp.ClientSession
	defer func() {
		if ctoSession != nil {
			ctoSession.Close()
		}
	}()
	mux.HandleFunc("POST /fake/cto-tool", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var q struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		ctoMu.Lock()
		defer ctoMu.Unlock()
		if ctoSession == nil {
			var config struct {
				MCP struct {
					Servers map[string]struct {
						Command     []string          `json:"command"`
						Environment map[string]string `json:"environment"`
					} `json:"servers"`
				} `json:"mcp"`
			}
			data, err := os.ReadFile(filepath.Join(cwd, "opencode.json"))
			if err != nil || json.Unmarshal(data, &config) != nil {
				http.Error(w, "bad config", 500)
				return
			}
			entry := config.MCP.Servers["agent-net-cto"]
			if len(entry.Command) == 0 {
				http.Error(w, "no MCP server", 500)
				return
			}
			cmd := exec.Command(entry.Command[0], entry.Command[1:]...)
			cmd.Env = workerEnv(os.Environ(), entry.Environment)
			sess, err := mcp.NewClient(&mcp.Implementation{Name: "fake-opencode", Version: "test"}, nil).Connect(context.Background(), &mcp.CommandTransport{Command: cmd}, nil)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			ctoSession = sess
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		out, err := ctoSession.CallTool(ctx, &mcp.CallToolParams{Name: q.Name, Arguments: q.Arguments})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		json.NewEncoder(w).Encode(out)
	})
	var err error
	if os.Getenv("FAKE_OC_LISTENER_FD") == "3" {
		f := os.NewFile(3, "fake-listener")
		var ln net.Listener
		ln, err = net.FileListener(f)
		f.Close()
		if err == nil {
			err = http.Serve(ln, mux)
		}
	} else {
		err = http.ListenAndServe(net.JoinHostPort(host, port), mux)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake opencode:", err)
		os.Exit(1)
	}
}

// fakeEdit writes and commits a file in dir, as a worker would.
func fakeEdit(dir string) {
	os.WriteFile(filepath.Join(dir, "work.txt"), []byte("hello\nworld\n"), 0o644)
	env := append(os.Environ(), "GIT_AUTHOR_NAME=w", "GIT_AUTHOR_EMAIL=w@example.com", "GIT_COMMITTER_NAME=w", "GIT_COMMITTER_EMAIL=w@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	for _, args := range [][]string{{"add", "work.txt"}, {"commit", "-q", "-m", "work"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		cmd.Run()
	}
}

// fakeOCPlugin is the agent-net plugin inside the fake OpenCode: one connection
// to the daemon for the session, which it opens again when it drops.
func fakeOCPlugin(client, sessionID, cwd string) {
	var location atomic.Int64
	location.Store(1 << 60)
	fakeOCPluginTracked(client, sessionID, cwd, &location, func(string) {})
}

func fakeOCPluginTracked(client, sessionID, cwd string, location *atomic.Int64, turn func(string)) {
	var previous int64
	for {
		previous = fakeOCPluginOnce(client, sessionID, cwd, location, previous, turn)
		time.Sleep(50 * time.Millisecond)
	}
}

func fakeOCPluginOnce(client, sessionID, cwd string, location *atomic.Int64, previous int64, turn func(string)) int64 {
	dir := fakeHarnessDir(cwd, "XDG_DATA_HOME")
	// Model an unloaded plugin context: only a location request boots it again.
	if os.Getenv("FAKE_OC_REQUIRE_LOCATION") != "" && location.Load() <= previous {
		return previous
	}

	c, err := net.Dial("unix", os.Getenv("AGENT_NET_SOCKET"))
	if err != nil {
		return previous
	}
	defer c.Close()
	generation := location.Load()
	var wmu sync.Mutex
	next := 0
	nextID := func() string {
		wmu.Lock()
		defer wmu.Unlock()
		next++
		return strconv.Itoa(next)
	}
	send := func(method string, params any) {
		b, _ := json.Marshal(map[string]any{"id": nextID(), "method": method, "params": params})
		wmu.Lock()
		c.Write(append(b, '\n'))
		wmu.Unlock()
	}
	send("hello", map[string]any{"client": client, "harness": client, "native_id": sessionID, "cwd": cwd, "status": "idle"})
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	results := map[string]chan string{}
	var rmu sync.Mutex
	waitTurn := make(chan struct{})
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Message protocol.Message `json:"message"`
			} `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if len(m.ID) > 0 {
			var id string
			json.Unmarshal(m.ID, &id)
			rmu.Lock()
			ch := results[id]
			rmu.Unlock()
			if ch != nil {
				text := string(m.Result)
				if m.Error != "" {
					text = "error: " + m.Error
				}
				ch <- text
			}
			continue
		}
		if m.Method != "deliver" {
			continue
		}
		msg := m.Params.Message
		if client == "pi" && os.Getenv("FAKE_PI_DROP_FIRST") != "" {
			marker := filepath.Join(dir, "fake-pi-dropped")
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				os.WriteFile(marker, []byte(msg.ID), 0600)
				continue
			}
			f, _ := os.OpenFile(filepath.Join(dir, "fake-pi-turns"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if f != nil {
				fmt.Fprintln(f, msg.ID)
				f.Close()
			}
		}
		detail := ""
		if client == "pi" {
			detail = "pi worker turn started"
		}
		send("delivered", map[string]any{"message_id": msg.ID, "ok": true, "detail": detail})
		body := msg.Body
		if location.Load() <= previous && location.Load() != 1<<60 {
			continue
		}
		if strings.Contains(body, "FAKE:missed-idle") {
			os.WriteFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active"), []byte(sessionID), 0600)
			send("status", map[string]any{"status": "busy"})
			turn(body)
			go func() {
				for {
					if _, err := os.Stat(filepath.Join(dir, "fake-end-turn")); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				os.Remove(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active"))
				close(waitTurn) // deliberately omit the idle event
			}()
			continue
		}
		if strings.Contains(body, "FAKE:queued-missed-idle") {
			go func() {
				<-waitTurn
				os.WriteFile(filepath.Join(dir, "fake-queued-delivered"), nil, 0600)
				for {
					if _, err := os.Stat(filepath.Join(dir, "fake-run-queued")); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				os.WriteFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active"), []byte(sessionID), 0600)
				turn(body)
				os.WriteFile(filepath.Join(dir, "fake-queued-started"), nil, 0600)
				for {
					if _, err := os.Stat(filepath.Join(dir, "fake-end-queued")); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				os.Remove(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active"))
				send("status", map[string]any{"status": "idle"})
			}()
			continue
		}
		if strings.Contains(body, "FAKE:wait-handback") {
			os.WriteFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active"), []byte(sessionID), 0600)
			send("status", map[string]any{"status": "busy"})
			turn(body)
			go func() {
				for {
					if _, err := os.Stat(filepath.Join(dir, "fake-opencode-finish")); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				id := nextID()
				ch := make(chan string, 1)
				rmu.Lock()
				results[id] = ch
				rmu.Unlock()
				b, _ := json.Marshal(map[string]any{"id": id, "method": "worker_handback", "params": map[string]any{"report": "first report"}})
				wmu.Lock()
				c.Write(append(b, '\n'))
				wmu.Unlock()
				<-ch
				os.Remove(filepath.Join(os.Getenv("XDG_DATA_HOME"), "fake-active"))
				send("status", map[string]any{"status": "idle"})
				close(waitTurn)
			}()
			continue
		}
		if strings.Contains(body, "FAKE:queued-handback") {
			go func() {
				<-waitTurn
				send("status", map[string]any{"status": "busy"})
				turn(body)
				send("worker_handback", map[string]any{"report": "second report"})
			}()
			continue
		}
		send("status", map[string]any{"status": "busy"})
		turn(body)
		switch {
		case strings.Contains(body, "FAKE:ignore"):
		case strings.Contains(body, "FAKE:localfail"):
			fakeOCLocalFailed.Store(true)
		case strings.Contains(body, "FAKE:unavailable-first="):
			_, rest, _ := strings.Cut(body, "FAKE:unavailable-first=")
			path := strings.Fields(rest)[0]
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
				f.Close()
				model, _ := fakeOCSessionModel.Load().(string)
				fakeOCUnavailable.Store(model)
			}
		case strings.Contains(body, "FAKE:modelfail"):
			// The provider refuses at once: no reply, no hand-back.
			fakeOCFailed.Store(true)
		case strings.Contains(body, "FAKE:start"):
			// A worker asking for another worker. It reports what the daemon said.
			id := nextID()
			ch := make(chan string, 1)
			rmu.Lock()
			results[id] = ch
			rmu.Unlock()
			b, _ := json.Marshal(map[string]any{"id": id, "method": "worker_start",
				"params": protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "child"}})
			wmu.Lock()
			c.Write(append(b, '\n'))
			wmu.Unlock()
			go func() {
				select {
				case text := <-ch:
					send("reply", map[string]any{"message_id": msg.ID, "body": "start result: " + text})
				case <-time.After(scaled(5 * time.Second)):
					send("reply", map[string]any{"message_id": msg.ID, "body": "start result: timeout"})
				}
			}()
		case strings.Contains(body, "FAKE:handback"):
			// What a model does at the end of its task: edit, then hand back.
			if strings.Contains(body, "FAKE:edit") {
				fakeEdit(cwd)
			}
			if strings.Contains(body, "FAKE:uid") {
				// Godot writes a .uid next to every resource. It is untracked
				// and is not work the worker meant to commit.
				os.WriteFile(filepath.Join(cwd, "sprite.uid"), []byte("uid://c0ffee\n"), 0o644)
			}
			status := ""
			if strings.Contains(body, "FAKE:blocked") {
				status = "blocked"
			}
			call := map[string]any{"report": "finished the task in " + cwd, "status": status}
			if strings.Contains(body, "FAKE:namedhead") {
				// The worker names the head it committed, as a real report does.
				if out, err := exec.Command("git", "-C", cwd, "rev-parse", "HEAD").Output(); err == nil {
					call["report"] = call["report"].(string) + "\nhead: " + strings.TrimSpace(string(out))
				}
			}
			if strings.Contains(body, "FAKE:partial") {
				// Two automatic continues may hand back partial again.
				os.WriteFile(filepath.Join(cwd, "fake-partial-continues"), []byte("2"), 0600)
				call["complete"] = false
			}
			send("worker_handback", call)
		case strings.Contains(body, "[agent-net] continue:"):
			// The daemon's own continue. Record it, and while the test asks for
			// partial hand-backs, hand back partial again after a moment, so a
			// test can see each phase before the next hand-back.
			noteFakeAutoContinue(cwd, body)
			if left := fakePartialLeft(cwd); left > 0 {
				time.Sleep(scaled(150 * time.Millisecond))
				os.WriteFile(filepath.Join(cwd, "fake-partial-continues"), []byte(strconv.Itoa(left-1)), 0600)
				send("worker_handback", map[string]any{"report": "finished the task in " + cwd, "complete": false})
			}
		case strings.Contains(body, "FAKE:edit"):
			fakeEdit(cwd)
			send("reply", map[string]any{"message_id": msg.ID, "body": "edited"})
		default:
			send("reply", map[string]any{"message_id": msg.ID, "body": "ok from worker (task was " + strconv.Itoa(len(body)) + " bytes)"})
		}
		send("status", map[string]any{"status": "idle"})
	}
	return generation
}

// noteFakeAutoContinue records a continue from the daemon, so a test can see
// that and how often the worker got one.
func noteFakeAutoContinue(cwd, body string) {
	f, err := os.OpenFile(filepath.Join(cwd, "fake-auto-continues"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	fmt.Fprintln(f, body)
	f.Close()
}

// fakeAutoContinueCount is how many automatic continues the fake got.
func fakeAutoContinueCount(cwd string) int {
	b, err := os.ReadFile(filepath.Join(cwd, "fake-auto-continues"))
	if err != nil {
		return 0
	}
	return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
}

// fakePartialLeft is how many more partial hand-backs the fake makes.
func fakePartialLeft(cwd string) int {
	b, err := os.ReadFile(filepath.Join(cwd, "fake-partial-continues"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// fakeOpenCodeCapabilities supplies either the old or current route set.
func fakeOpenCodeCapabilities(mux *http.ServeMux, old bool, auth func(*http.Request) bool, interrupt http.HandlerFunc) {
	action := "interrupt"
	if old {
		action = "abort"
	}
	mux.HandleFunc("POST /api/session/{id}/"+action, interrupt)
	if old {
		return
	}
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		paths := map[string]map[string]any{}
		for _, route := range []struct{ path, method string }{
			{"/api/info", "get"}, {"/api/agent", "get"}, {"/api/model", "get"}, {"/api/location", "get"},
			{"/api/session", "post"}, {"/api/session/active", "get"}, {"/api/session/{sessionID}", "get"}, {"/api/session/{sessionID}", "delete"},
			{"/api/session/{sessionID}/message", "get"}, {"/api/session/{sessionID}/prompt", "post"}, {"/api/session/{sessionID}/agent", "post"},
			{"/api/session/{sessionID}/model", "post"}, {"/api/session/{sessionID}/compact", "post"}, {"/api/session/{sessionID}/interrupt", "post"},
		} {
			if paths[route.path] == nil {
				paths[route.path] = map[string]any{}
			}
			paths[route.path][route.method] = map[string]any{}
		}
		json.NewEncoder(w).Encode(map[string]any{"info": map[string]any{"version": "2.2.1"}, "paths": paths})
	})
}

// withFakeOpenCodeRouteSets runs service scenarios with current discovery and
// with the legacy server, which has no OpenAPI document and only serves abort.
func withFakeOpenCodeRouteSets(t *testing.T, test func(*testing.T)) {
	t.Helper()
	for _, routes := range []struct{ name, old string }{
		{"v2.2.6", ""},
		{"legacy", "1"},
	} {
		t.Run(routes.name, func(t *testing.T) {
			t.Setenv("FAKE_OC_OLD_ROUTES", routes.old)
			test(t)
		})
	}
}

// ownerTextOf returns the owner's text of a CTO message, without its start block.
func ownerTextOf(text string) string {
	if !strings.HasPrefix(text, ctoCharterHead) {
		return text
	}
	if i := strings.Index(text, "\n\n"); i >= 0 {
		return text[i+2:]
	}
	return text
}
