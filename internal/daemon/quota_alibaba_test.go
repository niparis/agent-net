package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The bl payload below is what bl 2.14.0 printed on one of the owner's machines. Its
// per1MonthPercentage is a fraction (1 means all of the window is used) and its
// reset time is Unix milliseconds.
const blTokenPlanFullJSON = `{"per1MonthPercentage":1,"per1MonthResetTime":1797004800000,"hasQuotaData":true}`

// alibabaQuotaAXIJSON is quota-axi's own Alibaba row, which shows 2% used. The
// daemon must not report it: the Alibaba row comes from bl.
const alibabaQuotaAXIJSON = `{
  "generatedAt": "2026-11-28T12:00:00.000Z",
  "schemaVersion": 5,
  "providers": [
    {
      "provider": "alibaba",
      "plan": "token-plan",
      "windows": [
        {"id": "per1Week", "label": "week", "kind": "weekly", "percentRemaining": 98,
         "resetsAt": "2026-12-05T16:00:00.000Z"}
      ],
      "state": {"status": "fresh", "stale": false},
      "quotaSemantics": {"effectiveAvailability": []}
    }
  ]
}`

// fakeNode writes a Node that reports a supported version, so the quota
// reader's search path is built in dir.
func fakeNode(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\necho v22.19.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeBL writes an executable bl in dir. It records its arguments in argsFile,
// prints stdout, prints stderr and exits with code.
func fakeBL(t *testing.T, dir, stdout, stderr string, code int, argsFile string) {
	t.Helper()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + argsFile + "\n" +
		"cat <<'BL_EOF'\n" + stdout + "\nBL_EOF\n" +
		"printf '%s\\n' '" + stderr + "' >&2\n" +
		"exit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "bl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// useFakeBL lets bl on the search path run for this test. TestMain otherwise
// makes bl look missing.
func useFakeBL(t *testing.T) {
	t.Helper()
	restore := findBL
	findBL = searchBL
	t.Cleanup(func() { findBL = restore })
}

// useMissingBL makes bl look missing for this test.
func useMissingBL(t *testing.T) {
	t.Helper()
	restore := findBL
	findBL = func([]string) (string, error) { return "", errBLNotFound }
	t.Cleanup(func() { findBL = restore })
}

func TestParseBLTokenPlanReadsTheMonthlyFraction(t *testing.T) {
	row, err := parseBLTokenPlan([]byte(blTokenPlanFullJSON))
	if err != nil {
		t.Fatal(err)
	}
	if row.Provider != "alibaba" || row.Error != "" || len(row.Windows) != 1 {
		t.Fatalf("row: %+v", row)
	}
	w := row.Windows[0]
	if w.ID != "per1Month" || w.Kind != "monthly" || w.PercentUsed != 100 || !w.Exhausted {
		t.Errorf("window: %+v", w)
	}
	if w.ResetsAt != 1797004800 {
		t.Errorf("reset: %d, want 1797004800 (2026-12-11 16:00 UTC)", w.ResetsAt)
	}
	q := &protocol.Quotas{Providers: []protocol.QuotaProvider{row}}
	if _, ok := q.ExhaustedWindow("alibaba"); !ok {
		t.Error("a used-up token plan does not refuse alibaba models")
	}
}

func TestParseBLTokenPlanReadsTheFractionAsAPercent(t *testing.T) {
	cases := map[string]float64{
		`{"per1MonthPercentage":0,"hasQuotaData":true}`:    0,
		`{"per1MonthPercentage":0.25,"hasQuotaData":true}`: 25,
		`{"per1MonthPercentage":0.02,"hasQuotaData":true}`: 2,
		`{"per1MonthPercentage":42,"hasQuotaData":true}`:   42,
	}
	for payload, want := range cases {
		row, err := parseBLTokenPlan([]byte(payload))
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		if got := row.Windows[0].PercentUsed; got != want {
			t.Errorf("%s: percent used %v, want %v", payload, got, want)
		}
	}
}

func TestParseBLTokenPlanFallsBackToTheWeeklyFields(t *testing.T) {
	row, err := parseBLTokenPlan([]byte(`{"per1WeekPercentage":0.5,"per1WeekResetTime":1796400000000,"hasQuotaData":true}`))
	if err != nil {
		t.Fatal(err)
	}
	w := row.Windows[0]
	if w.ID != "per1Week" || w.Kind != "weekly" || w.PercentUsed != 50 || w.ResetsAt != 1796400000 {
		t.Errorf("weekly window: %+v", w)
	}
}

func TestParseBLTokenPlanRejectsUnreadableOutput(t *testing.T) {
	for _, payload := range []string{
		`not json`,
		`{"hasQuotaData":true}`,
		`{"per1MonthPercentage":1,"hasQuotaData":false}`,
		`{"per1MonthPercentage":250,"hasQuotaData":true}`,
	} {
		row, err := parseBLTokenPlan([]byte(payload))
		if err == nil {
			t.Errorf("%s: no error, row %+v", payload, row)
		}
	}
}

func TestRefreshQuotaReadsAlibabaFromBL(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	useFakeBL(t)
	dir := t.TempDir()
	fakeNode(t, dir)
	blArgs := filepath.Join(dir, "bl-args")
	fakeBL(t, dir, blTokenPlanFullJSON, "", 0, blArgs)
	path := fakeQuotaAXI(t, dir, alibabaQuotaAXIJSON+"\n", filepath.Join(dir, "args"))
	t.Setenv("PATH", t.TempDir())

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), path)
	if q == nil {
		t.Fatalf("no reading: %s", d.quota.errorText())
	}
	alibaba, ok := q.Provider("alibaba")
	if !ok || alibaba.Error != "" || len(alibaba.Windows) != 1 {
		t.Fatalf("alibaba row: %+v", alibaba)
	}
	if w := alibaba.Windows[0]; w.PercentUsed != 100 || w.ID != "per1Month" || w.ResetsAt != 1797004800 {
		t.Errorf("alibaba window is not bl's reading: %+v", w)
	}
	if got := strings.TrimSpace(string(mustRead(t, blArgs))); got != "usage token-plan --output json" {
		t.Errorf("bl arguments: %q", got)
	}
	// The first call is the reading; quota-axi --version is also recorded.
	argsLog := strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(dir, "args")))), "\n")
	if argsLog[0] != "--json --max-age 5m --no-credential-refresh" {
		t.Errorf("quota-axi arguments changed: %q", argsLog[0])
	}
}

func TestRefreshQuotaKeepsBLsSignInErrorSoTheAskOpens(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	useFakeBL(t)
	dir := t.TempDir()
	fakeNode(t, dir)
	fakeBL(t, dir, "", "Error: no console access token found; run bl auth login --console", 1, filepath.Join(dir, "bl-args"))
	path := fakeQuotaAXI(t, dir, alibabaQuotaAXIJSON+"\n", filepath.Join(dir, "args"))
	t.Setenv("PATH", t.TempDir())

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), path)
	if q == nil {
		t.Fatalf("no reading: %s", d.quota.errorText())
	}
	alibaba, _ := q.Provider("alibaba")
	if len(alibaba.Windows) != 0 || !strings.Contains(alibaba.Error, "no console access token found") {
		t.Fatalf("alibaba row: %+v", alibaba)
	}
	if !protocol.SignInNeeded("alibaba", alibaba.Error) {
		t.Errorf("the sign-in ask would not open for %q", alibaba.Error)
	}
}

func TestRefreshQuotaReportsNetworkFailureWithoutSignInAsk(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	useFakeBL(t)
	dir := t.TempDir()
	fakeNode(t, dir)
	stderr := `{"error":{"code":6,"message":"Network request failed: EAI_AGAIN: getaddrinfo EAI_AGAIN bailian-singapore-cs.alibabacloud.com","hint":"DNS resolution failed. Check DNS / network. If the DashScope host is wrong, check baseUrl (--base-url, bl config show --config token-plan, or use bl auth login --console)."}}`
	fakeBL(t, dir, "", stderr, 6, filepath.Join(dir, "bl-args"))
	path := fakeQuotaAXI(t, dir, alibabaQuotaAXIJSON+"\n", filepath.Join(dir, "args"))
	t.Setenv("PATH", t.TempDir())

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), path)
	if q == nil {
		t.Fatalf("no reading: %s", d.quota.errorText())
	}
	alibaba, _ := q.Provider("alibaba")
	if len(alibaba.Windows) != 0 || !strings.Contains(strings.ToLower(alibaba.Error), "network") {
		t.Fatalf("alibaba row does not explain network failure: %+v", alibaba)
	}
	if protocol.SignInNeeded("alibaba", alibaba.Error) {
		t.Fatalf("network failure opened a sign-in ask: %q", alibaba.Error)
	}
}

// alibabaBrokenQuotaAXIJSON is quota-axi's Alibaba row when it cannot read the
// login. Its error must not hide the reason bl is missing.
const alibabaBrokenQuotaAXIJSON = `{
  "generatedAt": "2026-11-28T12:00:00.000Z",
  "schemaVersion": 5,
  "providers": [
    {
      "provider": "alibaba",
      "plan": "token-plan",
      "windows": [],
      "state": {"status": "error", "stale": false},
      "error": "bl_usage_malformed_json"
    }
  ]
}`

func TestRefreshQuotaSaysWhenBLIsMissingAndQuotaAXIRowIsBroken(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	fakeNode(t, dir)
	path := fakeQuotaAXI(t, dir, alibabaBrokenQuotaAXIJSON+"\n", filepath.Join(dir, "args"))
	useMissingBL(t)

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), path)
	if q == nil {
		t.Fatalf("no reading: %s", d.quota.errorText())
	}
	alibaba, _ := q.Provider("alibaba")
	if alibaba.Error != errBLNotFound.Error() || len(alibaba.Windows) != 0 {
		t.Fatalf("alibaba row: %+v", alibaba)
	}
}

// A good quota-axi row stays when bl is missing. Replacing it with an error
// would stop the sign-in ask from closing after a good reading.
func TestRefreshQuotaKeepsGoodAlibabaRowWhenBLIsMissing(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	fakeNode(t, dir)
	path := fakeQuotaAXI(t, dir, alibabaQuotaAXIJSON+"\n", filepath.Join(dir, "args"))
	useMissingBL(t)

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), path)
	if q == nil {
		t.Fatalf("no reading: %s", d.quota.errorText())
	}
	alibaba, _ := q.Provider("alibaba")
	if alibaba.Error != "" || len(alibaba.Windows) != 1 {
		t.Fatalf("alibaba row was replaced: %+v", alibaba)
	}
}

func TestRefreshQuotaAddsNoAlibabaRowWhenBLIsMissing(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	fakeNode(t, dir)
	path := fakeQuotaAXI(t, dir, fakeQuotaJSON, filepath.Join(dir, "args"))
	useMissingBL(t)

	d := testQuotaDaemon()
	q := d.refreshQuota(context.Background(), path)
	if q == nil {
		t.Fatalf("no reading: %s", d.quota.errorText())
	}
	if _, ok := q.Provider("alibaba"); ok {
		t.Error("an owner without an Alibaba row got one")
	}
}
