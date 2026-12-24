package prunebackup

import (
	"os"
	"path/filepath"
	"testing"
)

// The same file reached through two directories includes a different relative
// file each time, and both must be indexed.
func TestIndexFileUses_RelativeIncludeThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"a/main": "$INCLUDE leaf\n", "a/leaf": "", "b/leaf": "",
		"a/again": "$INCLUDE twice foo\n$INCLUDE twice bar\n", "a/twice": "$INCLUDE below\n", "a/below": "",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../a/main", filepath.Join(dir, "b/main")); err != nil {
		t.Fatal(err)
	}

	// The server opens link/../leaf below the target's parent, not next to link.
	if err := os.MkdirAll(filepath.Join(dir, "a/sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/sub", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if got, want := resolvePath(dir+"/link/../leaf"), resolvePath(filepath.Join(dir, "a/leaf")); got != want {
		t.Errorf("resolvePath = %q, want %q", got, want)
	}

	uses, err := IndexFileUses([]ZoneFile{
		{Path: filepath.Join(dir, "a/main"), Backup: true},
		{Path: filepath.Join(dir, "b/main")},
		{Path: filepath.Join(dir, "a/again"), Backup: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]fileUse{
		"a/main":  {zones: 2, nonBackup: true},
		"a/leaf":  {zones: 1},
		"b/leaf":  {zones: 1, nonBackup: true},
		"a/twice": {zones: 2},
		"a/below": {zones: 2},
	} {
		if got := uses[resolvePath(filepath.Join(dir, name))]; got != want {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
}
