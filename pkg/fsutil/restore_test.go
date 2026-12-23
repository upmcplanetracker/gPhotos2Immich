package fsutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// U10: a failed in-place write (disk full) left config.json truncated while the
// program went on, and the next save started from an empty file.
func TestReplaceFileKeepsOldContentWhenTheWriteFails(t *testing.T) {
	dir := t.TempDir()
	path, journal := filepath.Join(dir, "config.json"), filepath.Join(dir, "journal")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	oldRename, oldWrite := rename, writeInPlace
	defer func() { rename, writeInPlace = oldRename, oldWrite }()
	rename = func(from, to string) error {
		if to == path {
			return syscall.EBUSY
		}
		return os.Rename(from, to)
	}
	for _, restorable := range []bool{true, false} {
		calls := 0
		writeInPlace = func(p string, data []byte, perm os.FileMode) error {
			if calls++; calls == 1 || !restorable {
				os.WriteFile(p, data[:1], perm)
				return syscall.ENOSPC
			}
			return WriteFileInPlace(p, data, perm)
		}
		if err := ReplaceFile(path, []byte("new content"), journal); err == nil {
			t.Fatal("expected an error")
		}
		got, _ := os.ReadFile(path)
		_, journalErr := os.Stat(journal)
		if restorable && (string(got) != "old" || journalErr == nil) {
			t.Errorf("content = %q, journal left = %v", got, journalErr == nil)
		}
		if !restorable && journalErr != nil {
			t.Error("without the old content the journal is the only copy; it must stay")
		}
	}
}
