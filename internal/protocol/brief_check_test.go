package protocol

import (
	"strings"
	"testing"
)

// A brief without any of the six old format sections is no longer refused:
// decision 0145 retired them. The paths it names still feed the overlap check.
func TestRetiredBriefFormatSectionsDoNotFail(t *testing.T) {
	task := "Fix the parser crash in internal/parser/parse.go. Keep it small."
	if paths := BriefPaths(task); len(paths) != 1 || paths[0] != "internal/parser/parse.go" {
		t.Fatalf("paths = %v, want the one file", paths)
	}
}

func TestBriefPaths(t *testing.T) {
	got := BriefPaths("Edit internal/gateway/brief.go and docs/reference.md, then check /tmp/x. See https://example.com/not/a/path.")
	want := []string{"internal/gateway/brief.go", "docs/reference.md", "/tmp/x"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %v, want %v", got, want)
	}
}

// The text that says to leave a file alone is blanked, and only up to the end of
// its own clause. The paths the worker is asked to change stay.
func TestBriefWithoutAvoidedKeepsWhatTheWorkerChanges(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"Do not touch internal/a/x.go. Change internal/b/y.go.", "internal/b/y.go"},
		{"Change internal/b/y.go, but do not touch internal/a/x.go.", "internal/b/y.go"},
		{"Do not touch internal/a/x.go but change internal/b/y.go.", "internal/b/y.go"},
		{"Do not touch internal/a/x.go and change internal/b/y.go.", "internal/b/y.go"},
		{"Change internal/b/y.go and internal/a/x.go is out of scope.", "internal/b/y.go"},
		{"Change internal/b/y.go, not internal/a/x.go.", "internal/b/y.go,internal/a/x.go"},
		{"Scope: not touch internal/a/x.go. Change internal/b/y.go.", "internal/b/y.go"},
		{"Scope: only runs scripts/test-changed.sh. Change internal/b/y.go.", "internal/b/y.go"},
		{"Evidence:\n- internal/a/x.go\nDone:\n- change internal/b/y.go", "internal/b/y.go"},
		{"Evidence:\n- internal/a/x.go\nDone:\n- change internal/a/x.go", "internal/a/x.go"},
		{"Run scripts/test-changed.sh. Change internal/b/y.go.", "internal/b/y.go"},
		{"Change scripts/test-changed.sh.", "scripts/test-changed.sh"},
		{"Done:\n- update scripts/test-changed.sh", "scripts/test-changed.sh"},
		{"Fix it so names do not swap in internal/a/x.go.", "internal/a/x.go"},
		{"the session never wakes in internal/a/x.go.", "internal/a/x.go"},
		{"Do not run the full package. Change internal/b/y.go.", "internal/b/y.go"},
		{"Do not touch internal/a/x.go. Change internal/b/y.go.", "internal/b/y.go"},
		{"Only runs scripts/test-changed.sh. Change internal/b/y.go.", "internal/b/y.go"},
		{"Leave internal/a/x.go, internal/b/y.go and cleanup.go alone. Change internal/c/z.go.", "internal/c/z.go"},
		{"Scope: Leave Daemon.Start, Daemon.Stop, cleanup.go and local.go alone. Change internal/b/y.go.", "internal/b/y.go"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := strings.Join(BriefPaths(BriefWithoutAvoided(tc.text)), ","); got != tc.want {
				t.Fatalf("paths = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBriefOverlapAllowed(t *testing.T) {
	if _, ok := BriefOverlapAllowed("Files: a.go"); ok {
		t.Fatal("a brief with no statement allowed overlap")
	}
	if reason, ok := BriefOverlapAllowed("Overlap OK: the other worker finishes first"); !ok || reason != "the other worker finishes first" {
		t.Fatalf("reason = %q ok = %v", reason, ok)
	}
	if _, ok := BriefOverlapAllowed("overlap ok:"); ok {
		t.Fatal("an empty reason allowed overlap")
	}
}

func TestBriefTaskKeyUsesTitleThenGoal(t *testing.T) {
	a := BriefTaskKey("s_caller", "shop", "Fix Parser", "Goal: owner asked\n")
	b := BriefTaskKey("s_caller", "shop", "  fix   parser ", "another task")
	if a != b {
		t.Fatalf("titles did not normalize: %q / %q", a, b)
	}
	c := BriefTaskKey("s_caller", "shop", "", "Goal: the owner asked \"fix the parser\"\nmore")
	d := BriefTaskKey("s_caller", "shop", "", "goal: THE OWNER ASKED \"FIX THE PARSER\"")
	if c != d {
		t.Fatalf("goals did not normalize: %q / %q", c, d)
	}
}

func TestBriefRepoPathsResolveOnlyBaseFiles(t *testing.T) {
	repo := WorkerBriefRepo{Root: "/repo/shop", Files: []string{"internal/parser.go", "internal/README.md", "docs/reference.md", "migrations.lock", "README"}}
	for _, tc := range []struct{ text, want string }{
		{"GOCACHE=/tmp/agent-net-gocache", ""},
		{"/home/owner/other/internal/parser.go", ""},
		{"$HOME/internal/parser.go", ""},
		{"~/internal/parser.go", ""},
		{"/repo/shop/internal/parser.go", "internal/parser.go"},
		{"/internal/parser.go", "internal/parser.go"},
		{"/internal", "internal/parser.go,internal/readme.md"},
		{"internal/new.go", ""},
		{"other/parser.go", ""},
		{"migrations.lock", "migrations.lock"},
		{"README", "readme"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := strings.Join(repo.Paths(tc.text), ","); got != tc.want {
				t.Fatalf("paths = %q, want %q", got, tc.want)
			}
		})
	}
}

// A running worker's brief names a directory as an area it reads, not every
// file the base tree holds now. FilePaths returns only the files the text names,
// so a file another change added since the worker started is not its work.
func TestBriefRepoFilePathsDoNotExpandDirectories(t *testing.T) {
	repo := WorkerBriefRepo{Root: "/repo/shop", Files: []string{"internal/gateway/brief.go", "internal/gateway/prices.go"}}
	if got := strings.Join(repo.Paths("internal/gateway"), ","); got != "internal/gateway/brief.go,internal/gateway/prices.go" {
		t.Fatalf("Paths = %q", got)
	}
	if got := repo.FilePaths("internal/gateway"); len(got) != 0 {
		t.Fatalf("FilePaths expanded a directory: %v", got)
	}
	if got := strings.Join(repo.FilePaths("internal/gateway/brief.go"), ","); got != "internal/gateway/brief.go" {
		t.Fatalf("FilePaths = %q", got)
	}
}

// A line range after a path and the punctuation around it are not part of the
// file name. The path resolves as the file, not as its folder.
func TestBriefRepoPathsKeepLineSuffixes(t *testing.T) {
	repo := WorkerBriefRepo{Root: "/repo/shop", Files: []string{
		"internal/daemon/workers.go", "internal/daemon/restart_speed_test.go", "internal/daemon/chief_start.go",
	}}
	text := "Files: internal/daemon/workers.go:1999-2078, and internal/daemon/restart_speed_test.go."
	if got := strings.Join(repo.Paths(text), ","); got != "internal/daemon/workers.go,internal/daemon/restart_speed_test.go" {
		t.Fatalf("paths = %q", got)
	}
}

// A folder the brief writes as a folder still expands to the files under it.
func TestBriefRepoPathsExpandAFolderWrittenAsItself(t *testing.T) {
	repo := WorkerBriefRepo{Root: "/repo/shop", Files: []string{
		"internal/daemon/workers.go", "internal/daemon/cleanup.go",
	}}
	if got := strings.Join(repo.Paths("Files: internal/daemon/"), ","); got != "internal/daemon/workers.go,internal/daemon/cleanup.go" {
		t.Fatalf("paths = %q", got)
	}
}

// A Go command's package argument is not a file the worker edits. A "./" path
// names a command target, so it never expands to the files under it. The same
// path written as a file still resolves.
func TestBriefRepoPathsDoNotExpandACommandTarget(t *testing.T) {
	repo := WorkerBriefRepo{Root: "/repo/shop", Files: []string{
		"internal/daemon/workers.go", "internal/daemon/cleanup.go",
	}}
	for _, text := range []string{
		"Done: go vet ./internal/daemon",
		"Done: go test ./internal/daemon/...",
	} {
		if got := repo.Paths(text); len(got) != 0 {
			t.Fatalf("%q expanded to %v", text, got)
		}
	}
	if got := strings.Join(repo.Paths("Change ./internal/daemon/workers.go."), ","); got != "internal/daemon/workers.go" {
		t.Fatalf("a ./ file did not resolve: %q", got)
	}
}

func TestBriefRepoPathsMatchOnlyUniqueBareFilenames(t *testing.T) {
	repo := WorkerBriefRepo{Root: "/repo/shop", Files: []string{
		"internal/daemon/claude_mouse.go", "internal/daemon/workers.go", "internal/gateway/workers.go",
	}}
	for _, tc := range []struct{ text, want string }{
		{"claude_mouse.go", "internal/daemon/claude_mouse.go"},
		{"workers.go", ""},
		{"/claude_mouse.go", ""},
		{"/internal/daemon/workers.go", "internal/daemon/workers.go"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := strings.Join(repo.Paths(tc.text), ","); got != tc.want {
				t.Fatalf("paths = %q, want %q", got, tc.want)
			}
		})
	}
	// A root file does not override an ambiguous bare name.
	repo.Files = append(repo.Files, "workers.go")
	if got := repo.Paths("workers.go"); len(got) != 0 {
		t.Fatalf("ambiguous root basename matched: %v", got)
	}
	if got := strings.Join(repo.Paths("/workers.go"), ","); got != "workers.go" {
		t.Fatalf("explicit root file = %q", got)
	}
}
