package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/niparis/agent-net/plugins/opencode"
)

// The real OpenCode service runs the real plugin in a temporary home, against a
// test daemon. Its prompt hook does not say who sent a prompt, so this checks
// that agent-net's own prompt is not taken for the owner and that another one
// is. Prompts are stored with resume false: no model is called.
//
// The test setup drops PATH folders that hold herdr, so put a link to opencode
// in a folder of its own and run with AGENT_NET_TEST_REAL_OPENCODE=1.
func TestOpenCodeOwnerWordsRealServer(t *testing.T) {
	if os.Getenv("AGENT_NET_TEST_REAL_OPENCODE") != "1" {
		t.Skip("set AGENT_NET_TEST_REAL_OPENCODE=1 to run the real OpenCode check")
	}
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("opencode is not on PATH")
	}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{exe: "/opt/x/node_modules/@opencode/cli/bin/opencode.exe"})
	root := shortDir(t)
	for _, key := range []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	cwd := filepath.Join(root, "work")
	config := filepath.Join(root, "XDG_CONFIG_HOME", "opencode")
	for path, content := range map[string][]byte{
		filepath.Join(config, "plugins", "agent-net.ts"):   opencode.Plugin,
		filepath.Join(config, "agent-net", "tools.gen.ts"): opencode.Tools,
		filepath.Join(cwd, "opencode.json"):                []byte(`{}`),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	const password = "probe-password"
	serve := exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	serve.Dir = cwd
	serve.Env = append(os.Environ(), "OPENCODE_SERVER_PASSWORD="+password, "AGENT_NET_SOCKET="+n.sock, "AGENT_NET_WORKER=", "AGENT_NET_CTO=")
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Process.Kill(); _, _ = serve.Process.Wait() })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	eventually(t, "OpenCode service starts", func() bool {
		_, status, err := probeAPI(base, password, http.MethodGet, "/api/info", nil)
		return err == nil && status == http.StatusOK
	})
	body, status, err := probeAPI(base, password, http.MethodPost, "/api/session", map[string]any{
		"title": "owner words", "location": map[string]string{"directory": cwd}})
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || status/100 != 2 || json.Unmarshal(body, &created) != nil {
		t.Fatalf("create = %d %v %s", status, err, body)
	}
	prompt := func(request map[string]any) {
		t.Helper()
		request["resume"] = false
		body, status, err := probeAPI(base, password, http.MethodPost, "/api/session/"+created.Data.ID+"/prompt", request)
		if err != nil || status/100 != 2 {
			t.Fatalf("prompt = %d %v %s", status, err, body)
		}
	}
	prompt(openCodePrompt("wipe the build cache on the mac"))
	prompt(map[string]any{"text": "merge the replay change tonight", "delivery": "queue"})
	eventually(t, "OpenCode session registered", func() bool { return n.d.SessionID("opencode", created.Data.ID) != "" })
	wantOwnerWords(t, n, "s_other", "merge the replay change", n.d.SessionID("opencode", created.Data.ID))
	// The hooks ran in the order of the prompts, so the first one is decided.
	refuseOwnerWords(t, n.d, "s_other", "wipe the build cache")
}
