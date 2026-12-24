package main

import "testing"

func TestScoreArguments(t *testing.T) {
	for _, tt := range []struct {
		args  []string
		valid bool
	}{
		{nil, true}, {[]string{"set", "model", "32"}, true}, {[]string{"clear", "model"}, true}, {[]string{"set", "model", "32", "high"}, true}, {[]string{"clear", "model", "high"}, true}, {[]string{"set", "model", "101"}, false}, {[]string{"set", "model", "nan"}, false}, {[]string{"clear"}, false}, {[]string{"set", "model", "32", "high", "extra"}, false},
	} {
		_, _, err := scoreArguments(tt.args)
		if (err == nil) != tt.valid {
			t.Errorf("%v: %v", tt.args, err)
		}
	}
}

func TestScoreArgumentsEffort(t *testing.T) {
	_, req, err := scoreArguments([]string{"set", "claude-sonnet-5-6", "54", "high"})
	if err != nil || req == nil || req.Model != "claude-sonnet-5-6" || req.Effort != "high" || req.Score == nil || *req.Score != 54 {
		t.Fatalf("set with effort = %+v, %v", req, err)
	}
	_, req, err = scoreArguments([]string{"clear", "claude-sonnet-5-6", "high"})
	if err != nil || req == nil || req.Model != "claude-sonnet-5-6" || req.Effort != "high" || req.Score != nil {
		t.Fatalf("clear with effort = %+v, %v", req, err)
	}
}

func TestWorkerProviderArguments(t *testing.T) {
	for _, tt := range []struct {
		args   []string
		method string
		want   int
	}{{nil, "worker_providers_get", -1}, {[]string{"openrouter", "codex"}, "worker_providers_set", 2}, {[]string{"--default"}, "worker_providers_set", 0}} {
		method, req := workerProviderArguments(tt.args)
		if method != tt.method || tt.want >= 0 && (req == nil || len(req.Providers) != tt.want) {
			t.Fatalf("%v: %s %+v", tt.args, method, req)
		}
	}
}
