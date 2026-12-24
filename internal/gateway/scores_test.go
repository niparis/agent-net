package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScoresRoutes(t *testing.T) {
	t.Parallel()
	g, err := New(Options{DataDir: seededDataDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	_, token, err := g.Store().CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, tok, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/v1/scores", bytes.NewBufferString(body))
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		g.Handler().ServeHTTP(w, r)
		return w
	}
	if got := request(http.MethodGet, "", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized: %d", got.Code)
	}
	if got := request(http.MethodPut, token, `{"model":"test/model","score":42}`); got.Code != http.StatusOK {
		t.Fatalf("set: %d %s", got.Code, got.Body)
	}
	if got := request(http.MethodGet, token, ""); !bytes.Contains(got.Body.Bytes(), []byte(`"score":42`)) {
		t.Fatalf("get: %s", got.Body)
	}
	if got := request(http.MethodPut, token, `{"model":"test/model","score":101}`); got.Code != http.StatusBadRequest {
		t.Fatalf("invalid: %d", got.Code)
	}
	if got := request(http.MethodPut, token, `{"model":"test/model","effort":" high ","score":42}`); got.Code != http.StatusBadRequest {
		t.Fatalf("invalid effort: %d", got.Code)
	}
	if got := request(http.MethodPut, token, `{"model":"test/model"}`); got.Code != http.StatusOK || bytes.Contains(got.Body.Bytes(), []byte(`"score":42`)) {
		t.Fatalf("clear: %d %s", got.Code, got.Body)
	}
}

func TestDifficultySettings(t *testing.T) {
	t.Parallel()
	g, err := New(Options{DataDir: seededDataDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	_, token, err := g.Store().CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/v1/difficulty", bytes.NewBufferString(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		g.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request(http.MethodPut, `{"hard":45}`); w.Code != 200 {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodGet, ""); !bytes.Contains(w.Body.Bytes(), []byte(`"hard":45`)) {
		t.Fatalf("get: %s", w.Body)
	}
	if w := request(http.MethodPut, `{"hard":101}`); w.Code != 400 {
		t.Fatalf("invalid: %d", w.Code)
	}
}

func TestWorkerProvidersSettings(t *testing.T) {
	t.Parallel()
	g, err := New(Options{DataDir: seededDataDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	_, token, err := g.Store().CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, tok, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/v1/worker-providers", bytes.NewBufferString(body))
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		g.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request(http.MethodGet, "", ""); w.Code != 401 {
		t.Fatalf("unauthorized %d", w.Code)
	}
	if w := request(http.MethodPut, token, `{"providers":["openrouter","codex"]}`); w.Code != 200 {
		t.Fatalf("set %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodGet, token, ""); !bytes.Contains(w.Body.Bytes(), []byte(`"openrouter"`)) {
		t.Fatalf("get %s", w.Body)
	}
	if w := request(http.MethodPut, token, `{"providers":["bad/name"]}`); w.Code != 400 {
		t.Fatalf("invalid %d", w.Code)
	}
}
