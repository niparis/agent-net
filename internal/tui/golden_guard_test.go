package tui

import (
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestUnreadGoldens(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"read.golden", "orphan.golden", "other.png"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var read sync.Map
	read.Store("read", true)
	if got, want := unreadGoldens(dir, &read), []string{"orphan.golden"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unread goldens = %q, want %q", got, want)
	}
}
