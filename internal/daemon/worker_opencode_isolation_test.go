package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCodePrivateAuth(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	script := "#!/bin/sh\ncase \"$2\" in\nexport) printf '[{\"secret\":\"test\"}]' ;;\nimport) test \"$XDG_DATA_HOME\" = \"$EXPECTED_DATA\" || exit 1; umask 077; mkdir -p \"$XDG_DATA_HOME/opencode\"; cat > \"$XDG_DATA_HOME/opencode/imported\" ;;\n*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "worker", "data")
	t.Setenv("EXPECTED_DATA", data)
	if err := copyOpenCodeAuth(t.Context(), bin, data, filepath.Join(dir, "worker", "state")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(data, "opencode", "imported"))
	if err != nil || string(b) != `[{"secret":"test"}]` {
		t.Fatalf("import: %q %v", b, err)
	}
}

// A failed export or import says why, as OpenCode wrote it on stderr. An error
// can echo what it read, so no credential reaches the text.
func TestOpenCodeAuthErrorSaysWhyWithoutCredentials(t *testing.T) {
	// A refresh token has no shape that redact.Secrets knows.
	const creds = `[{"id":"c1","value":{"type":"oauth","refresh":"rt_throwaway0123456789"}}]`
	for _, tc := range []struct{ fails, want string }{
		{"export", "cannot export OpenCode credentials: exit status 1: Error: database is locked token=[REDACTED]"},
		{"import", "cannot import OpenCode credentials: exit status 1: Error: database is locked token=[REDACTED] got [REDACTED]"},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "opencode")
		script := "#!/bin/sh\nfail() { printf 'Error: database is locked\\n  token=hunter2hunter2 %s\\n' \"$1\" >&2; exit 1; }\n" +
			"case \"$2\" in\n" +
			"export) [ " + tc.fails + " = export ] && fail; printf '%s' '" + creds + "' ;;\n" +
			"import) fail 'got rt_throwaway0123456789' ;;\nesac\n"
		if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		err := copyOpenCodeAuth(t.Context(), bin, filepath.Join(dir, "data"), filepath.Join(dir, "state"))
		if err == nil || strings.TrimSpace(err.Error()) != tc.want {
			t.Errorf("%s: got %q\nwant %q", tc.fails, err, tc.want)
		}
	}
}
