package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

func TestGatewayStartedLog(t *testing.T) {
	if os.Getenv("GATEWAY_START_HELPER") == "1" {
		if err := cmdGateway(context.Background(), []string{"--listen", "127.0.0.1:0", "--data", os.Getenv("AGENT_NET_GATEWAY_DATA")}); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayStartedLog$")
	cmd.Env = append(os.Environ(), "GATEWAY_START_HELPER=1", "HOME="+dir, "AGENT_NET_CONFIG_DIR="+filepath.Join(dir, "config"), "AGENT_NET_STATE_DIR="+filepath.Join(dir, "state"), "AGENT_NET_SOCKET="+filepath.Join(dir, "socket"), "AGENT_NET_GATEWAY_DATA="+filepath.Join(dir, "gateway"), "AGENT_NET_CLAUDE_SESSIONS_DIR="+filepath.Join(dir, "claude"))
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	scanner := bufio.NewScanner(stderr)
	re := regexp.MustCompile(`event=gateway\.started ms=\d+ init_ms=\d+ open_ms=\d+ migrate_ms=\d+ store_ready_ms=\d+ cert_ms=\d+ gateway_ready_ms=\d+ setup_ms=\d+ listen_ms=\d+`)
	for scanner.Scan() {
		if re.MatchString(scanner.Text()) {
			t.Log("step: start gateway with a temporary store")
			t.Logf("frame: %s", scanner.Text())
			return
		}
	}
	t.Fatalf("startup log missing: %v (context: %v)", scanner.Err(), ctx.Err())
}
