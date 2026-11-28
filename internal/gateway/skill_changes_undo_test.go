package gateway

import (
	"path/filepath"
	"testing"
)

// Undo by id keeps working for both kinds of change, and an id of the other
// kind is refused.
func TestSkillChangesUndoWorksForBothKinds(t *testing.T) {
	t.Parallel()
	g, _ := archiveFixture(t)
	dir := t.TempDir()
	folder, hash := archiveSkillFolder(t, filepath.Join(dir, "demo"), "---\ndescription: Demo.\n---\nbody\n")
	added, err := g.skillArchivePut(skillContentOf(t, "demo", folder, hash), skillArchiveSource{Kind: "machine", Node: "n", Path: folder}, "owner", false)
	if err != nil {
		t.Fatal(err)
	}
	set := setSkills(t, g.store, "global", "", []string{"demo"}, nil, nil)
	if set.Change == "" {
		t.Fatalf("set: %+v", set)
	}
	if _, err := g.skillArchiveUndo(set.Change, "owner"); err == nil {
		t.Fatal("an archive undo took a list change")
	}
	if _, err := g.store.SkillListUndo(added.Change); err == nil {
		t.Fatal("a list undo took an archive change")
	}
	if _, err := g.store.SkillListUndo(set.Change); err != nil {
		t.Fatalf("undo of the list change: %v", err)
	}
	if _, err := g.skillArchiveUndo(added.Change, "owner"); err != nil {
		t.Fatalf("undo of the add: %v", err)
	}
}
