package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// herdr's client and server must speak the same protocol, and `herdr --remote`
// wants the same version on both machines: when they differ it offers, with yes
// as the default, to put the client's version on the other machine, even over
// a newer one. So agent-net brings the older side up to date before an Enter,
// and never opens a machine whose herdr is newer than the client here.

const herdrInstallURL = "https://herdr.dev/install.sh"

// herdrUpdateWait is how long an Enter waits for an update. It is shorter than
// the gateway's wait for the other machine (relayUsageTopWait). The install
// goes on after it.
const herdrUpdateWait = 12 * time.Second

// A run that leaves herdr too old is not repeated at once: the next one waits
// herdrRetryFirst, and each further wait doubles up to herdrRetryMax. The
// owner approved the unattended install with this limit (decision 0224).
const (
	herdrRetryFirst = 10 * time.Minute
	herdrRetryMax   = 6 * time.Hour
)

// herdrRetry is that wait. It is kept in memory: a restarted daemon tries at
// once.
type herdrRetry struct {
	wait  time.Duration
	after time.Time
}

func (r *herdrRetry) failed(now time.Time) {
	r.wait = min(max(2*r.wait, herdrRetryFirst), herdrRetryMax)
	r.after = now.Add(r.wait)
}

// herdrVersionEntry is what one herdr binary last answered to --version.
type herdrVersionEntry struct {
	modified time.Time
	size     int64
	version  string
}

// HerdrVersion is the version of the herdr binary at path, such as "0.9.5", or
// "" when it does not say.
func HerdrVersion(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(line)
	if len(fields) > 0 && strings.EqualFold(fields[0], "herdr") {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimPrefix(fields[0], "v")
}

var herdrReleaseRe = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)

// herdrOlder says a is an older release than b. A version that cannot be read
// is never older or newer, so it never starts an install.
func herdrOlder(a, b string) bool {
	x, y := herdrReleaseRe.FindStringSubmatch(a), herdrReleaseRe.FindStringSubmatch(b)
	if x == nil || y == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return false
}

func herdrNewest(a, b string) string {
	if a == "" || herdrOlder(a, b) {
		return b
	}
	return a
}

// herdrVersion is HerdrVersion, asked again only when the file changed.
func (d *Daemon) herdrVersion(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	d.herdrVersionMu.Lock()
	e, ok := d.herdrVersions[path]
	d.herdrVersionMu.Unlock()
	if ok && e.modified.Equal(st.ModTime()) && e.size == st.Size() {
		return e.version
	}
	e = herdrVersionEntry{modified: st.ModTime(), size: st.Size(), version: HerdrVersion(context.Background(), path)}
	if e.version != "" {
		d.herdrVersionMu.Lock()
		if d.herdrVersions == nil {
			d.herdrVersions = make(map[string]herdrVersionEntry)
		}
		d.herdrVersions[path] = e
		d.herdrVersionMu.Unlock()
	}
	return e.version
}

// herdrServerVersion is the version of agent-net's running herdr server, or ""
// when none answers. It asks the socket itself: a client older than the server
// is refused every other way.
func (d *Daemon) herdrServerVersion(bin string) string {
	d.herdrOwnMu.Lock()
	socket := d.herdrOwnSocket
	d.herdrOwnMu.Unlock()
	if socket == "" {
		socket, _, _ = d.agentNetHerdrSocket(bin)
	}
	if socket == "" {
		return ""
	}
	var ping struct {
		Version string `json:"version"`
	}
	if err := herdrAPI(socket, "ping", struct{}{}, &ping); err != nil {
		return ""
	}
	return ping.Version
}

// herdrPeerVersion is the herdr version another machine has to match to open a
// pane here: that of the binary, or of agent-net's server when it is newer.
func (d *Daemon) herdrPeerVersion() string {
	bin := d.herdrBinary("")
	if bin == "" {
		return ""
	}
	return herdrNewest(d.herdrVersion(bin), d.herdrServerVersion(bin))
}

// herdrCatchUp installs the newest herdr when the one here is older than
// agent-net's own server, or than peer, the version of the machine at the
// other end. It reports whether herdr here is newer than before.
func (d *Daemon) herdrCatchUp(ctx context.Context, peer string) bool {
	if d.cfg.InstallHerdr == nil {
		return false
	}
	bin := d.herdrBinary("")
	// The installer cannot replace the copy that node.json names.
	if bin == "" || bin == d.cfg.HarnessPaths["herdr"] {
		return false
	}
	have := d.herdrVersion(bin)
	want := herdrNewest(d.herdrServerVersion(bin), herdrReleaseRe.FindString(peer))
	if !herdrOlder(have, want) {
		return false
	}
	timer := time.NewTimer(herdrUpdateWait)
	defer timer.Stop()
	done := d.installHerdr(have, want)
	if done == nil {
		return false
	}
	select {
	case <-done:
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
	return herdrOlder(have, d.herdrVersion(d.herdrBinary("")))
}

// installHerdr starts the installer unless it already runs, and returns a
// channel that closes when it ends. It returns nil during the wait after a run
// that did not help.
func (d *Daemon) installHerdr(have, want string) <-chan struct{} {
	d.herdrVersionMu.Lock()
	defer d.herdrVersionMu.Unlock()
	if d.herdrInstalling != nil {
		return d.herdrInstalling
	}
	if time.Now().Before(d.herdrRetry.after) {
		return nil
	}
	done := make(chan struct{})
	d.herdrInstalling = done
	ctx := d.ctoCtx
	if ctx == nil {
		ctx = context.Background()
	}
	d.bg.Add(1)
	go func() {
		defer d.bg.Done()
		d.herdrLogf("herdr %s is older than %s: running herdr's installer", have, want)
		err := d.cfg.InstallHerdr(ctx)
		// The installer can put a newer copy beside the one in use.
		d.forgetBinary("herdr")
		current := false
		if err != nil {
			d.herdrLogf("herdr was not updated: %v", err)
		} else if bin := d.herdrBinary(""); bin != "" {
			now := d.herdrVersion(bin)
			current = now != "" && !herdrOlder(now, want)
			d.herdrLogf("herdr is now %s at %s", now, bin)
			d.moveOlderHerdrServer(bin)
		}
		d.herdrVersionMu.Lock()
		if current {
			d.herdrRetry = herdrRetry{}
		} else {
			d.herdrRetry.failed(time.Now())
		}
		wait := d.herdrRetry.wait
		d.herdrInstalling = nil
		d.herdrVersionMu.Unlock()
		if !current {
			d.herdrLogf("herdr is still older than %s: the installer can run again in %s", want, wait)
		}
		close(done)
	}()
	return done
}

// moveOlderHerdrServer asks for agent-net's herdr server when it is now older
// than bin, so it is moved into bin before something else is refused by it.
func (d *Daemon) moveOlderHerdrServer(bin string) {
	if !herdrOlder(d.herdrServerVersion(bin), d.herdrVersion(bin)) {
		return
	}
	if _, err := d.agentNetHerdr(bin); err != nil {
		d.herdrLogf("agent-net's herdr server still runs the older herdr: %v", err)
	}
}

// stampHerdrVersion tells the asking machine which herdr it needs to open the
// pane of a plan that leaves this machine.
func (d *Daemon) stampHerdrVersion(plan protocol.EnterPlan) protocol.EnterPlan {
	if plan.HerdrPane != "" {
		plan.HerdrVersion = d.herdrPeerVersion()
	}
	return plan
}

// InstallHerdr runs herdr's documented Linux and macOS installer, which puts
// the newest release in ~/.local/bin and never uses sudo.
func InstallHerdr(ctx context.Context) error {
	curl, err := exec.LookPath("curl")
	if err != nil {
		return errors.New("curl is not installed")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		return errors.New("sh is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	var fetchErr bytes.Buffer
	fetch := exec.CommandContext(ctx, curl, "-fsSL", herdrInstallURL)
	fetch.Stderr = &fetchErr
	script, err := fetch.Output()
	if err != nil {
		return fmt.Errorf("download the installer: %s", lastInstallerLine(fetchErr.String(), err))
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

var ansiSGR = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// lastInstallerLine returns the last non-empty line of a command's output,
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
