package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// setOwnerScores writes the owner overrides the same way handleScoresSet does.
func setOwnerScores(t *testing.T, s *Store, scores []protocol.ModelScore) {
	t.Helper()
	raw, err := json.Marshal(scores)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES (?,'network','network','',?,0) ON CONFLICT (key,level,scope,item) DO UPDATE SET value=excluded.value`,
		scoresKey, string(raw), s.now().UnixNano()); err != nil {
		t.Fatal(err)
	}
}

// A profile row carries the score of its resolved model and effort. An owner
// override replaces the embedded score for that model.
func TestWorkerProfileListIncludesModelScore(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("host", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeHello(node, "host", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetNodeHarnesses(node, []protocol.HarnessInfo{{Name: "claude", SignedIn: "yes", Models: []string{"claude-haiku-5-5"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddWorkerProfile(protocol.WorkerProfile{Name: "haiku high", Harness: "claude", Model: "claude-haiku-5-5", Effort: "high"}, "owner"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s, conns: map[string]*nodeConn{node: {id: node}}}

	list := func() protocol.WorkerProfile {
		t.Helper()
		v, err := g.workerProfileAction(context.Background(), node, "worker.profile.list", protocol.WorkerProfileFrame{})
		if err != nil {
			t.Fatal(err)
		}
		return v.([]protocol.WorkerProfile)[0]
	}

	embedded := list()
	if embedded.Score == nil || *embedded.Score != 29.6 || embedded.ScoreSource != "artificialanalysis" {
		t.Fatalf("embedded score: %+v", embedded)
	}

	setOwnerScores(t, s, []protocol.ModelScore{{Match: "claude-haiku-5-5", Score: 55, Source: "owner"}})
	overridden := list()
	if overridden.Score == nil || *overridden.Score != 55 || overridden.ScoreSource != "owner" {
		t.Fatalf("owner override did not win: %+v", overridden)
	}
}

// Each profile gets the owner override for its own effort. A score set for
// one effort does not replace the others, and clearing one leaves the rest.
func TestWorkerProfileListPerEffortOwnerScores(t *testing.T) {
	t.Parallel()
	gw, err := New(Options{DataDir: seededDataDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	s := gw.Store()
	node, token, err := s.CreateNode("host", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeHello(node, "host", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetNodeHarnesses(node, []protocol.HarnessInfo{{Name: "claude", SignedIn: "yes", Models: []string{"claude-sonnet-5-6"}}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		name, effort string
	}{
		{"sonnet 5.6 medium", "medium"},
		{"sonnet 5.6 high", "high"},
		{"sonnet 5.6 xhigh", "xhigh"},
	} {
		if err := s.AddWorkerProfile(protocol.WorkerProfile{Name: p.name, Harness: "claude", Model: "claude-sonnet-5-6", Effort: p.effort}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/v1/scores", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		gw.Handler().ServeHTTP(w, r)
		return w
	}
	for _, body := range []string{
		`{"model":"claude-sonnet-5-6","effort":"medium","score":49}`,
		`{"model":"claude-sonnet-5-6","effort":"high","score":54}`,
		`{"model":"claude-sonnet-5-6","effort":"xhigh","score":57}`,
	} {
		if w := put(body); w.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", body, w.Code, w.Body)
		}
	}
	list := func() map[string]protocol.WorkerProfile {
		t.Helper()
		v, err := gw.workerProfileAction(context.Background(), node, "worker.profile.list", protocol.WorkerProfileFrame{})
		if err != nil {
			t.Fatal(err)
		}
		rows := map[string]protocol.WorkerProfile{}
		for _, p := range v.([]protocol.WorkerProfile) {
			rows[p.Name] = p
		}
		return rows
	}
	want := map[string]float64{"sonnet 5.6 medium": 49, "sonnet 5.6 high": 54, "sonnet 5.6 xhigh": 57}
	rows := list()
	for name, score := range want {
		row := rows[name]
		if row.Score == nil || *row.Score != score || row.ScoreSource != "owner" {
			t.Fatalf("%s profile score = %+v, want %v", name, row, score)
		}
	}
	if w := put(`{"model":"claude-sonnet-5-6","effort":"high"}`); w.Code != http.StatusOK {
		t.Fatalf("clear high: %d %s", w.Code, w.Body)
	}
	scores, err := s.scores()
	if err != nil || len(scores) != 2 {
		t.Fatalf("after clearing high, stored scores = %+v, %v", scores, err)
	}
	rows = list()
	for name, score := range map[string]float64{"sonnet 5.6 medium": 49, "sonnet 5.6 xhigh": 57} {
		row := rows[name]
		if row.Score == nil || *row.Score != score {
			t.Fatalf("%s after clearing high = %+v", name, row)
		}
	}
	// An override with no effort applies to any effort without replacing one.
	if w := put(`{"model":"claude-sonnet-5-6","score":45}`); w.Code != http.StatusOK {
		t.Fatalf("set no effort: %d %s", w.Code, w.Body)
	}
	rows = list()
	if row := rows["sonnet 5.6 high"]; row.Score == nil || *row.Score != 45 || row.ScoreSource != "owner" {
		t.Fatalf("high did not get the no-effort override: %+v", row)
	}
	if row := rows["sonnet 5.6 medium"]; row.Score == nil || *row.Score != 49 {
		t.Fatalf("medium lost its effort override: %+v", row)
	}
}

// A model row lists every score effort that matches it.
func TestMachineGetListsModelScores(t *testing.T) {
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("host", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeHello(node, "host", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetNodeHarnesses(node, []protocol.HarnessInfo{{Name: "claude", Models: []string{"claude-haiku-5-5", "unscored-model"}}}); err != nil {
		t.Fatal(err)
	}
	nc, _ := fakeModelNodeFor(t, map[string][]string{"claude": {"claude-haiku-5-5", "unscored-model"}})
	nc.id = node
	g := &Gateway{store: s, conns: map[string]*nodeConn{node: nc}}

	out, err := g.MachineGet(context.Background(), protocol.MachineGetRequest{Machine: "host", Include: []string{"models"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Models == nil {
		t.Fatal("no models page")
	}
	var haiku *protocol.MachineModelRow
	for i := range out.Models.Items {
		if out.Models.Items[i].ID == "claude-haiku-5-5" {
			haiku = &out.Models.Items[i]
		}
		if out.Models.Items[i].ID == "unscored-model" && len(out.Models.Items[i].Scores) != 0 {
			t.Fatalf("unscored model got scores: %+v", out.Models.Items[i])
		}
	}
	if haiku == nil {
		t.Fatalf("haiku row missing: %+v", out.Models.Items)
	}
	want := []protocol.ModelEffortScore{
		{Effort: "low", Score: 18.6, Source: "artificialanalysis"},
		{Effort: "medium", Score: 24.6, Source: "artificialanalysis"},
		{Effort: "high", Score: 29.6, Source: "artificialanalysis"},
		{Effort: "xhigh", Score: 34.3, Source: "artificialanalysis"},
		{Effort: "max", Score: 36.2, Source: "artificialanalysis"},
	}
	if !reflect.DeepEqual(haiku.Scores, want) {
		t.Fatalf("haiku scores = %+v, want %+v", haiku.Scores, want)
	}
}

// The score command stamps the owner's score with the time he set it, so a
// pause can be ordered against the model he named for a worker (decision
// 0191).
func TestOwnerScoreKeepsWhenItWasSet(t *testing.T) {
	t.Parallel()
	gw, err := New(Options{DataDir: seededDataDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	gw.store.now = func() time.Time { return at }
	_, token, err := gw.Store().CreateNode("laptop", "linux")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPut, "/v1/scores", strings.NewReader(`{"model":"claude-opus-5-5","score":0}`))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	scores, err := gw.store.scores()
	if err != nil || len(scores) != 1 || scores[0].SetAt != at.UnixNano() {
		t.Fatalf("stored scores: %+v %v", scores, err)
	}
}
