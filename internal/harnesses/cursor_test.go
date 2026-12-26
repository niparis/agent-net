package harnesses

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func cursorOptions(t *testing.T, dirs ...string) Options {
	t.Helper()
	return Options{PATH: dirs[0], Dirs: dirs[1:], LoginShellPATH: func(context.Context) string { return "" }}
}

func TestDetectCursorVersionModelsAndSignIn(t *testing.T) {
	root := t.TempDir()
	script(t, root, "cursor-agent", `case "$1" in
--version) echo 2026.09.15-fake ;;
--list-models) printf 'Available models\nauto - Auto (default)\ncomposer-x - Composer X\nmodel-alpha - Model Alpha\n' ;;
esac`)
	got := Detect(context.Background(), cursorOptions(t, root))
	if len(got) != 1 || got[0].Name != "cursor" {
		t.Fatalf("got %+v, want one cursor entry", got)
	}
	h := got[0]
	if h.Version != "2026.09.15-fake" {
		t.Errorf("version = %q", h.Version)
	}
	if h.SignedIn != "yes" {
		t.Errorf("signed_in = %q, want yes", h.SignedIn)
	}
	want := []string{"auto", "composer-x", "model-alpha"}
	if !reflect.DeepEqual(h.Models, want) {
		t.Errorf("models = %v, want %v", h.Models, want)
	}
}

func TestDetectCursorSignedOut(t *testing.T) {
	root := t.TempDir()
	script(t, root, "cursor-agent", `case "$1" in
--version) echo 2026.09.15-fake ;;
--list-models) echo "Error: Authentication required. Please run 'cursor-agent login' first." >&2; exit 1 ;;
esac`)
	got := Detect(context.Background(), cursorOptions(t, root))
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	if got[0].SignedIn != "no" || got[0].Models != nil {
		t.Fatalf("signed out: %+v", got[0])
	}
}

func TestDetectCursorTimeoutGivesUnknown(t *testing.T) {
	root := t.TempDir()
	script(t, root, "cursor-agent", `case "$1" in
--version) echo 2026.09.15-fake ;;
--list-models) /bin/sleep 2 ;;
esac`)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	got := Detect(ctx, cursorOptions(t, root))
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	if got[0].SignedIn != "" || got[0].Models != nil {
		t.Fatalf("timeout must be unknown: %+v", got[0])
	}
}

func TestParseCursorModels(t *testing.T) {
	out := "\x1b[32mAvailable models\x1b[0m\n" +
		"\n" +
		"Loading models...\n" +
		"  zeta-model - Zeta Model\n" +
		"alpha-model - Alpha Model (default)\n" +
		"alpha-model - duplicate\n" +
		"beta-model\tBeta Model\n" +
		"Tip: use --model to select one\n" +
		"no-spaces-with:bad\n"
	want := []string{"alpha-model", "beta-model", "zeta-model"}
	if got := ParseCursorModels(out); !reflect.DeepEqual(got, want) {
		t.Errorf("ParseCursorModels = %v, want %v", got, want)
	}
	if got := ParseCursorModels("Available models\n\n"); got != nil {
		t.Errorf("empty list = %v, want nil", got)
	}
}

func TestListModelsCursor(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "cursor-agent")
	script(t, root, "cursor-agent", `case "$1" in
--list-models) printf 'Available models\ndynamic-one - Dynamic One\ndynamic-two - Dynamic Two\n' ;;
esac`)
	got, err := ListModels(context.Background(), "cursor", bin, cursorOptions(t, root))
	if err != nil {
		t.Fatalf("ListModels(cursor): %v", err)
	}
	want := []string{"dynamic-one", "dynamic-two"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListModels(cursor) = %v, want %v", got, want)
	}
}
