package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWriteFileAtomicReplacesAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "state.json")
	if err := WriteFileAtomic(path, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "two" {
		t.Fatalf("content = %q", got)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestWriteFileAtomicFailedRenameKeepsOldContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	old := rename
	rename = func(string, string) error { return syscall.EIO }
	t.Cleanup(func() { rename = old })

	if err := WriteFileAtomic(path, []byte("new"), 0644); err == nil {
		t.Fatal("expected an error")
	}
	got, _ := os.ReadFile(path)
	if string(got) != "old" {
		t.Fatalf("content = %q, want the old file untouched", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestReplaceFileFallsBackInPlaceAndRemovesJournal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	journal := filepath.Join(dir, "data", "config.json.pending")
	if err := os.WriteFile(path, []byte("old"), 0640); err != nil {
		t.Fatal(err)
	}
	old := rename
	// Only the bind-mounted target refuses a rename; the journal in the data
	// directory is a normal file.
	rename = func(from, to string) error {
		if to == path {
			return syscall.EBUSY
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = old })

	if err := ReplaceFile(path, []byte(`{"new":true}`), journal); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != `{"new":true}` {
		t.Fatalf("content = %q", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0640 {
		t.Fatalf("mode = %v, want the existing mode kept", info.Mode().Perm())
	}
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal should be removed after a complete write, stat err = %v", err)
	}
}

func TestReplaceFileFallsBackWhenTempFileFails(t *testing.T) {
	// A read-only root filesystem with a bind-mounted config.json allows
	// writing the file itself but not creating a sibling temp file.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{}"), 0640); err != nil {
		t.Fatal(err)
	}
	old := createTemp
	createTemp = func(d, p string) (*os.File, error) {
		if d == dir {
			return nil, syscall.EROFS
		}
		return os.CreateTemp(d, p)
	}
	t.Cleanup(func() { createTemp = old })

	if err := ReplaceFile(path, []byte(`{"a":1}`), filepath.Join(dir, "data", "j")); err != nil {
		t.Fatalf("read-only rootfs fallback failed: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != `{"a":1}` {
		t.Fatalf("content = %s", got)
	}
}

func TestRecoverReplaceFinishesTruncatedWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	journal := filepath.Join(dir, "config.json.pending")
	full := `{"apiURL":"http://immich","googlePhotos":[]}`
	for _, cut := range []int{0, 7, len(full) - 1} {
		if err := os.WriteFile(journal, []byte(full), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(full[:cut]), 0644); err != nil {
			t.Fatal(err)
		}
		result, err := RecoverReplace(path, journal)
		if err != nil || result != RecoverCompleted {
			t.Fatalf("cut %d: result = %v, err = %v", cut, result, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != full {
			t.Fatalf("cut %d: content = %q", cut, got)
		}
		if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cut %d: journal not removed", cut)
		}
	}
}

func TestRecoverReplaceNeverOverwritesOtherContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	journal := filepath.Join(dir, "config.json.pending")
	os.WriteFile(journal, []byte(`{"new":1}`), 0600)
	os.WriteFile(path, []byte(`{"hand":"edit"}`), 0644)

	result, err := RecoverReplace(path, journal)
	if err != nil || result != RecoverSetAside {
		t.Fatalf("result = %v, err = %v", result, err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != `{"hand":"edit"}` {
		t.Fatalf("content = %q, the existing file must be kept", got)
	}
	if _, err := os.Stat(journal + ".unapplied"); err != nil {
		t.Fatalf("journal should be set aside: %v", err)
	}

	// Already complete: only the journal goes.
	os.WriteFile(journal, []byte(`{"hand":"edit"}`), 0600)
	if result, _ := RecoverReplace(path, journal); result != RecoverDiscarded {
		t.Fatalf("result = %v, want discarded", result)
	}
	if result, _ := RecoverReplace(path, journal); result != RecoverNone {
		t.Fatalf("result = %v, want none without a journal", result)
	}
}

func TestQuarantineMovesFileAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sync-state.json")
	if name, err := Quarantine(path); name != "" || err != nil {
		t.Fatalf("missing file: %q %v", name, err)
	}
	os.WriteFile(path, []byte("{broken"), 0644)
	name, err := Quarantine(path)
	if err != nil || !strings.HasPrefix(filepath.Base(name), "sync-state.json.corrupt-") {
		t.Fatalf("name = %q, err = %v", name, err)
	}
	if got, _ := os.ReadFile(name); string(got) != "{broken" {
		t.Fatalf("quarantined content = %q", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("original should be gone")
	}
}

type failingReader struct{ sent bool }

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "partial"), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func TestCopyToFileNeverLeavesPartialFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "asset.jpg")
	if _, err := CopyToFile(path, &failingReader{}, 0644); err == nil {
		t.Fatal("expected an error")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("files left after a failed copy: %v", entries)
	}
	if _, err := CopyToFile(path, strings.NewReader("complete"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "complete" {
		t.Fatalf("content = %q", got)
	}
}

func TestResetDirRemovesLeftovers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	os.MkdirAll(filepath.Join(dir, "acct"), 0755)
	os.WriteFile(filepath.Join(dir, "acct", "stale.jpg"), []byte("x"), 0644)
	if err := ResetDir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("leftovers: %v", entries)
	}
}

func TestRemoveStaleTemp(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	for name, age := range map[string]time.Time{".state.json.1.tmp": old, ".state.json.2.tmp": time.Now(), "state.json": old, "notes.tmp": old, ".hidden": old} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, age, age)
	}
	if n := RemoveStaleTemp(dir, time.Hour); n != 1 {
		t.Fatalf("removed %d files, want only the old temporary one", n)
	}
	if _, err := os.Stat(filepath.Join(dir, ".state.json.1.tmp")); !os.IsNotExist(err) {
		t.Fatal("stale file is still there")
	}
}

func TestDataDirProblem(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if problem := DataDirProblem(dir); problem != "" {
		t.Fatalf("a missing directory is created: %s", problem)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v, err = %v", left, err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if problem := DataDirProblem(file); !strings.Contains(problem, "not writable") || strings.Contains(problem, "chown") {
		t.Errorf("chown doesn't fix this: %q", problem)
	}

	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	want := fmt.Sprintf("chown -R %d:%d", os.Getuid(), os.Getgid())
	if problem := DataDirProblem(dir); !strings.Contains(problem, dir) || !strings.Contains(problem, want) {
		t.Errorf("problem = %q", problem)
	}
}
