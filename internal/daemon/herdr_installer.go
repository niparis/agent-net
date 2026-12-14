package daemon

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const herdrInstallURL = "https://herdr.dev/install.sh"

// The installer script runs as the user, with nobody watching, so the download
// is bounded: HTTPS only, few redirects and a size far above the script's few
// kilobytes (docs/security.md).
const (
	herdrInstallerMax       = 1 << 20
	herdrInstallerRedirects = 5
)

// InstallHerdr runs herdr's documented Linux and macOS installer, which puts
// the newest release in ~/.local/bin and never uses sudo.
func InstallHerdr(ctx context.Context) error {
	sh, err := exec.LookPath("sh")
	if err != nil {
		return errors.New("sh is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	script, err := fetchHerdrInstaller(ctx, herdrInstallURL, nil)
	if err != nil {
		return fmt.Errorf("download the installer: %w", err)
	}
	var out bytes.Buffer
	install := exec.CommandContext(ctx, sh)
	install.Stdin = bytes.NewReader(script)
	install.Stdout = &out
	install.Stderr = &out
	if err := install.Run(); err != nil {
		return fmt.Errorf("installer: %s", lastInstallerLine(out.String(), err))
	}
	return nil
}

// fetchHerdrInstaller downloads the installer script at url. roots is nil
// outside tests, which trusts the system's certificates.
func fetchHerdrInstaller(ctx context.Context, url string, roots *x509.CertPool) ([]byte, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refused a redirect that is not https")
		}
		if len(via) > herdrInstallerRedirects {
			return fmt.Errorf("refused more than %d redirects", herdrInstallerRedirects)
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server answered %s", resp.Status)
	}
	script, err := io.ReadAll(io.LimitReader(resp.Body, herdrInstallerMax+1))
	if err != nil {
		return nil, err
	}
	if len(script) > herdrInstallerMax {
		return nil, fmt.Errorf("the script is larger than %d bytes", herdrInstallerMax)
	}
	return script, nil
}

var ansiSGR = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// lastInstallerLine returns the last non-empty line of the installer's output,
// without color escapes. Herdr's installer decorates its output, and its reason
// is the last line.
func lastInstallerLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(ansiSGR.ReplaceAllString(lines[i], "")); line != "" {
			return line
		}
	}
	return err.Error()
}
