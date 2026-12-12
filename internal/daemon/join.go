package daemon

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// NodeConfig is the content of node.json.
type NodeConfig struct {
	GatewayURL string `json:"gateway_url"`
	NodeID     string `json:"node_id"`
	Token      string `json:"token"`
	CASHA256   string `json:"ca_sha256"`
	// Hostname pins the name this machine shows on the network. Edited by hand;
	// without it the name is worked out by Hostname.
	Hostname string `json:"hostname,omitempty"`
	// NoLaunch makes this machine refuse workers (`agent-net setup --no-launch`).
	NoLaunch bool `json:"no_launch,omitempty"`
	// NoAutoUpgrade disables daemon catch-up upgrades across setup runs.
	NoAutoUpgrade bool `json:"no_auto_upgrade,omitempty"`
	// EnterSSH turns on entering a session on another machine through ssh from
	// the TUI (decision 0002, W16). It is on when absent; false turns it off.
	// EnterSSHHosts maps a host name to the ssh target to use for it (an alias
	// or user@host). Both are edited by hand.
	EnterSSH      *bool             `json:"enter_ssh,omitempty"`
	EnterSSHHosts map[string]string `json:"enter_ssh_hosts,omitempty"`
	// ModelProviders lists the model providers to prefer, first is best, when
	// a loose model name matches models of several providers (W17). For
	// example ["opencode-go", "opencode"]. Edited by hand.
	ModelProviders []string `json:"model_providers,omitempty"`
	// QuotaAXI is an absolute path to quota-axi, when it is not on PATH or in
	// ~/.local/bin (decision 0022). Edited by hand.
	QuotaAXI string `json:"quota_axi,omitempty"`
	// HarnessPaths overrides where a harness binary is, by harness name. Herdr
	// uses "herdr" here before its own search (docs/reference.md). Edited by
	// hand.
	HarnessPaths map[string]string `json:"harness_paths,omitempty"`
	// Workers sets the worker limits and timeouts. Absent fields take the
	// defaults of decision 0002.
	Workers *NodeWorkers `json:"workers,omitempty"`
}

// EnterSSHEnabled says whether the TUI may enter a session on another machine
// through ssh. An unset enter_ssh means on; only an explicit false turns it off.
func (nc NodeConfig) EnterSSHEnabled() bool { return nc.EnterSSH == nil || *nc.EnterSSH }

// NodeWorkers is the "workers" part of node.json. Durations are Go durations
// such as "60m" or "4h".
type NodeWorkers struct {
	DeleteSessions *bool `json:"delete_sessions,omitempty"`
	// Max is the hard cap of workers on the machine (default 12).
	Max        int    `json:"max,omitempty"`
	Idle       string `json:"idle,omitempty"`
	IdleNotice string `json:"idle_notice,omitempty"`
	MaxAge     string `json:"max_age,omitempty"`
	OwnerGrace string `json:"owner_grace,omitempty"`
	// CPUTarget is the 5-minute CPU busy percent above which no worker starts
	// (default 75); the 5-minute load average is held to it too. MemReserve is
	// the memory that stays free, such as "2GB" (default: the larger of 1.5GB
	// and 10 percent of RAM). QueueTimeout is how long a start may wait in the
	// queue (default 2h). StartGap is the least time between two worker starts
	// (default 6s; "0s" or a negative duration turns it off).
	CPUTarget              float64 `json:"cpu_target,omitempty"`
	MemReserve             string  `json:"mem_reserve,omitempty"`
	QueueTimeout           string  `json:"queue_timeout,omitempty"`
	BackgroundStartTimeout string  `json:"background_start_timeout,omitempty"`
	StartGap               string  `json:"start_gap,omitempty"`
	CacheMaxAge            string  `json:"cache_max_age,omitempty"`
	TmpMaxAge              string  `json:"tmp_max_age,omitempty"`
	// OSSandbox lists the projects that have the OS sandbox on by name
	// (bubblewrap on Linux, sandbox-exec on macOS); "*" means every project.
	// Pi and OpenCode workers are in it by default, so this list only adds
	// that a Claude worker of the project is refused. OSSandboxOff lists the
	// projects whose Pi and OpenCode workers run without it. Both are edited
	// by hand. See docs/design/worker-os-sandbox.md.
	OSSandbox    projectList `json:"os_sandbox,omitempty"`
	OSSandboxOff projectList `json:"os_sandbox_off,omitempty"`
}

// parseSize reads a size such as "2GB", "1536MB" or "1.5GiB" into bytes.
func parseSize(s string) (uint64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	mult := float64(1)
	for _, u := range []struct {
		suffix string
		mult   float64
	}{{"gib", 1 << 30}, {"gb", 1 << 30}, {"g", 1 << 30}, {"mib", 1 << 20}, {"mb", 1 << 20}, {"m", 1 << 20}} {
		if strings.HasSuffix(t, u.suffix) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suffix)), u.mult
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("not a size like 2GB or 1536MB: %q", s)
	}
	return uint64(v * mult), nil
}

// WorkerSettings returns the worker settings of node.json.
func (nc NodeConfig) WorkerSettings() (WorkerSettings, error) {
	var s WorkerSettings
	if nc.Workers == nil {
		return s, nil
	}
	s.DeleteSessions = nc.Workers.DeleteSessions
	s.Max = nc.Workers.Max
	if nc.Workers.CPUTarget != 0 {
		if nc.Workers.CPUTarget < 0 || nc.Workers.CPUTarget > 100 {
			return s, errors.New("node.json: workers.cpu_target must be a percent between 1 and 100")
		}
		s.CPUTarget = nc.Workers.CPUTarget
	}
	if nc.Workers.MemReserve != "" {
		n, err := parseSize(nc.Workers.MemReserve)
		if err != nil {
			return s, fmt.Errorf("node.json: workers.mem_reserve: %v", err)
		}
		s.MemReserve = n
	}
	for _, f := range []struct {
		name string
		in   string
		out  *time.Duration
	}{{"idle", nc.Workers.Idle, &s.Idle}, {"idle_notice", nc.Workers.IdleNotice, &s.IdleNotice}, {"max_age", nc.Workers.MaxAge, &s.MaxAge}, {"owner_grace", nc.Workers.OwnerGrace, &s.OwnerGrace},
		{"queue_timeout", nc.Workers.QueueTimeout, &s.QueueTimeout}, {"background_start_timeout", nc.Workers.BackgroundStartTimeout, &s.BackgroundStartTimeout}} {
		if f.in == "" {
			continue
		}
		d, err := time.ParseDuration(f.in)
		if err != nil || d <= 0 {
			return s, fmt.Errorf("node.json: workers.%s must be a duration like 60m, not %q", f.name, f.in)
		}
		*f.out = d
	}
	// StartGap may be zero: unlike the timeouts above, zero means "no gap".
	// Filled reads zero as the default, so zero is stored as a negative
	// duration, which filled keeps as "no gap".
	if nc.Workers.StartGap != "" {
		d, err := time.ParseDuration(nc.Workers.StartGap)
		if err != nil {
			return s, fmt.Errorf("node.json: workers.start_gap must be a duration like 6s, not %q", nc.Workers.StartGap)
		}
		if d == 0 {
			d = -1
		}
		s.StartGap = d
	}
	for _, f := range []struct {
		name string
		in   string
		out  *time.Duration
	}{
		{"cache_max_age", nc.Workers.CacheMaxAge, &s.CacheMaxAge},
		{"tmp_max_age", nc.Workers.TmpMaxAge, &s.TmpMaxAge},
	} {
		if f.in != "" {
			d, err := time.ParseDuration(f.in)
			if err != nil || d < 0 {
				return s, fmt.Errorf("node.json: workers.%s must be a duration like 24h, not %q", f.name, f.in)
			}
			if d == 0 {
				d = -1
			}
			*f.out = d
		}
	}
	if s.Max < 0 {
		return s, errors.New("node.json: workers.max must not be negative")
	}
	for _, p := range nc.Workers.OSSandbox {
		if strings.TrimSpace(p) == "" {
			return s, errors.New(`node.json: workers.os_sandbox must list project names, or "*" for every project`)
		}
		s.OSSandbox = append(s.OSSandbox, strings.TrimSpace(p))
	}
	for _, p := range nc.Workers.OSSandboxOff {
		if strings.TrimSpace(p) == "" {
			return s, errors.New(`node.json: workers.os_sandbox_off must list project names, or "*" for every project`)
		}
		s.OSSandboxOff = append(s.OSSandboxOff, strings.TrimSpace(p))
	}
	return s, nil
}

// SetNoLaunch writes the no_launch setting into node.json in dir.
func SetNoLaunch(dir string, noLaunch bool) error {
	path := filepath.Join(dir, "node.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var nc NodeConfig
	if err := json.Unmarshal(raw, &nc); err != nil {
		return err
	}
	nc.NoLaunch = noLaunch
	out, _ := json.MarshalIndent(nc, "", "  ")
	return os.WriteFile(path, out, 0o600)
}

// SetNoAutoUpgrade saves the automatic upgrade preference in node.json.
func SetNoAutoUpgrade(dir string, disabled bool) error {
	path := filepath.Join(dir, "node.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("node.json is not an object")
	}
	if disabled {
		fields["no_auto_upgrade"] = json.RawMessage("true")
	} else {
		delete(fields, "no_auto_upgrade")
	}
	return writeNodeJSON(filepath.Join(dir, "node.json"), fields)
}

// writeNodeJSON replaces node.json atomically with the given fields. It keeps
// every field the caller did not set.
func writeNodeJSON(path string, fields map[string]json.RawMessage) error {
	out, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".node.json.*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(out); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// LoadNode reads node.json and ca.pem from dir.
func LoadNode(dir string) (NodeConfig, []byte, error) {
	var nc NodeConfig
	raw, err := os.ReadFile(filepath.Join(dir, "node.json"))
	if err != nil {
		return nc, nil, fmt.Errorf("not joined yet (run `agent-net join`): %w", err)
	}
	if err := json.Unmarshal(raw, &nc); err != nil {
		return nc, nil, err
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		return nc, nil, err
	}
	if fp, err := protocol.CertFingerprint(ca); err != nil || fp != nc.CASHA256 {
		return nc, nil, errors.New("ca.pem does not match the fingerprint in node.json")
	}
	return nc, ca, nil
}

// PinnedClient returns an HTTP client that trusts only the given CA.
func PinnedClient(caPEM []byte) (*http.Client, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("bad CA certificate")
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		// An idle timeout, so a client that is dropped does not hold its
		// connection to the gateway open forever.
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 16},
	}, nil
}

// ParseJoinString splits https://host:port#code#ca-sha256.
func ParseJoinString(s string) (url, code, fp string, err error) {
	parts := strings.Split(strings.TrimSpace(s), "#")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", errors.New("join string must look like https://host:7420#CODE#ca-sha256")
	}
	if !strings.HasPrefix(parts[0], "https://") {
		return "", "", "", errors.New("join string must use https://")
	}
	return strings.TrimRight(parts[0], "/"), parts[1], strings.ToLower(parts[2]), nil
}

// fetchCA reads the CA certificate a gateway serves. It is not trusted until
// its fingerprint matches the one this machine already knows.
func fetchCA(ctx context.Context, url string) ([]byte, string, error) {
	bootstrap := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url+"/v1/ca", nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := bootstrap.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch CA: %w", err)
	}
	caPEM, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if err != nil {
		return nil, "", err
	}
	fp, err := protocol.CertFingerprint(caPEM)
	if err != nil {
		return nil, "", fmt.Errorf("gateway sent a bad CA: %w", err)
	}
	return caPEM, fp, nil
}

// Join fetches the gateway CA, checks it against the fingerprint in the join
// string, enrolls this node and writes node.json and ca.pem into dir.
func Join(ctx context.Context, joinString, dir string) (NodeConfig, error) {
	url, code, fp, err := ParseJoinString(joinString)
	if err != nil {
		return NodeConfig{}, err
	}
	caPEM, got, err := fetchCA(ctx, url)
	if err != nil {
		return NodeConfig{}, err
	}
	if got != fp {
		return NodeConfig{}, fmt.Errorf("CA fingerprint mismatch: join string has %s, gateway presented %s", fp, got)
	}
	client, err := PinnedClient(caPEM)
	if err != nil {
		return NodeConfig{}, err
	}
	// Joining again keeps this machine's own settings, including a host name
	// set by hand.
	var old NodeConfig
	if raw, err := os.ReadFile(filepath.Join(dir, "node.json")); err == nil {
		if json.Unmarshal(raw, &old) != nil {
			old = NodeConfig{}
		}
	}
	host := Hostname(old.Hostname)
	body, _ := json.Marshal(map[string]string{"code": code, "hostname": host, "os": runtime.GOOS})
	req, _ := http.NewRequestWithContext(ctx, "POST", url+"/v1/enroll", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return NodeConfig{}, fmt.Errorf("enroll: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return NodeConfig{}, fmt.Errorf("enroll refused: %s", strings.TrimSpace(string(msg)))
	}
	var out struct {
		NodeID string `json:"node_id"`
		Token  string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return NodeConfig{}, err
	}
	nc := NodeConfig{GatewayURL: url, NodeID: out.NodeID, Token: out.Token, CASHA256: fp}
	nc.NoLaunch, nc.NoAutoUpgrade, nc.Workers, nc.Hostname = old.NoLaunch, old.NoAutoUpgrade, old.Workers, old.Hostname
	nc.EnterSSH, nc.EnterSSHHosts = old.EnterSSH, old.EnterSSHHosts
	nc.HarnessPaths = old.HarnessPaths
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nc, err
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), caPEM, 0o644); err != nil {
		return nc, err
	}
	raw, _ := json.MarshalIndent(nc, "", "  ")
	return nc, os.WriteFile(filepath.Join(dir, "node.json"), raw, 0o600)
}

// ChangeGateway points an already joined machine at another gateway URL. The
// new address must serve the CA this machine pinned and accept its token, so
// the machine keeps its node ID and token. It writes node.json and returns the
// previous and new gateway URLs. Nothing is written when a check fails.
func ChangeGateway(ctx context.Context, gatewayURL, dir string) (oldURL, newURL string, err error) {
	nc, _, err := LoadNode(dir)
	if err != nil {
		return "", "", err
	}
	url := strings.TrimRight(strings.TrimSpace(gatewayURL), "/")
	if !strings.HasPrefix(url, "https://") || len(url) == len("https://") {
		return "", "", errors.New("gateway URL must look like https://host:7420")
	}
	caPEM, fp, err := fetchCA(ctx, url)
	if err != nil {
		return "", "", err
	}
	if fp != nc.CASHA256 {
		return "", "", fmt.Errorf("the gateway at %s has a different CA (sha256 %s, this machine has %s); nothing changed", url, fp, nc.CASHA256)
	}
	client, err := PinnedClient(caPEM)
	if err != nil {
		return "", "", err
	}
	if err := checkNodeToken(ctx, client, url, nc.NodeID, nc.Token); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, "node.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", "", err
	}
	if fields == nil {
		return "", "", errors.New("node.json is not an object")
	}
	value, _ := json.Marshal(url)
	fields["gateway_url"] = value
	if err := writeNodeJSON(path, fields); err != nil {
		return "", "", err
	}
	return nc.GatewayURL, url, nil
}

// checkNodeToken asks a gateway whether it knows this machine's token. The
// integrations read is a small authenticated route that changes nothing.
func checkNodeToken(ctx context.Context, client *http.Client, url, nodeID, token string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url+"/v1/integrations", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Agent-Net-Node-ID", nodeID)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("reach the gateway at %s: %w", url, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("the gateway at %s does not accept this machine's token; nothing changed", url)
	case http.StatusGone:
		return fmt.Errorf("the gateway at %s says this machine was removed from the network; join again with a join string", url)
	}
	return fmt.Errorf("the gateway at %s answered HTTP %d; nothing changed", url, resp.StatusCode)
}
