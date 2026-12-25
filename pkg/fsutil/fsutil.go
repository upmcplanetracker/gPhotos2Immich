// Package fsutil holds the crash-safe file helpers shared by every package that
// persists state. A process can be killed at any instruction (container stop
// timeout, OOM, power loss), so every write here leaves either the old or the
// new content on disk, never a mix.
package fsutil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Hooks for tests. They default to the os functions.
var (
	createTemp   = os.CreateTemp
	rename       = os.Rename
	writeInPlace = WriteFileInPlace
)

// WriteFileAtomic replaces path with data. The data is written to a unique
// temporary file in the same directory, flushed to disk, renamed over path and
// the directory entry is flushed too, so a crash leaves either the previous
// file or the complete new one. Missing parent directories are created with
// mode 0755 (0700 when perm has no group or other bits).
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	dirMode := os.FileMode(0755)
	if perm&0077 == 0 {
		dirMode = 0700
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("create directory for %s: %w", path, err)
	}
	tmp, err := createTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if err := writeAndSync(tmp, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	committed = true
	SyncDir(dir)
	return nil
}

// writeAndSync writes data to f, sets its mode, flushes it and closes it.
func writeAndSync(f *os.File, data []byte, perm os.FileMode) error {
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// SyncDir flushes a directory entry so a completed rename survives a crash.
// Errors are ignored: some file systems do not support fsync on directories,
// and the rename itself already succeeded.
func SyncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// WriteFileInPlace rewrites an existing file through its own inode. It is the
// fallback for a file that cannot be replaced by rename, such as a single-file
// bind mount. It is not atomic; callers that need crash safety pair it with a
// journal (see ReplaceFile).
func WriteFileInPlace(path string, data []byte, perm os.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// ReplaceFile replaces path with data, preferring an atomic rename. When the
// rename is impossible (read-only parent directory, or path is a bind-mount
// point that returns EBUSY), it falls back to rewriting the file in place.
// Before that non-atomic write it stores the complete new content in journal,
// so RecoverReplace can finish a write that was cut short. An empty journal
// path skips the journal. When the in-place write fails (disk full), the previous
// content is put back, so a running program does not go on with a truncated
// file. The existing file mode is kept; a new file is private (0600), because
// config.json holds API keys.
func ReplaceFile(path string, data []byte, journal string) error {
	mode := os.FileMode(0600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	atomicErr := WriteFileAtomic(path, data, mode)
	if atomicErr == nil {
		return nil
	}
	if journal != "" {
		if err := WriteFileAtomic(journal, data, 0600); err != nil {
			return fmt.Errorf("%v; journal for in-place write: %w", atomicErr, err)
		}
	}
	previous, readErr := os.ReadFile(path)
	if err := writeInPlace(path, data, mode); err != nil {
		if readErr == nil && writeInPlace(path, previous, mode) == nil {
			if journal != "" {
				_ = os.Remove(journal)
			}
			return fmt.Errorf("%v; write in place: %w; the previous content was kept", atomicErr, err)
		}
		// The journal stays: RecoverReplace finishes the write on the next
		// start if the file was left truncated.
		return fmt.Errorf("%v; write in place: %w", atomicErr, err)
	}
	if journal != "" {
		_ = os.Remove(journal)
	}
	return nil
}

// RecoverResult reports what RecoverReplace did.
type RecoverResult int

const (
	// RecoverNone means there was no journal.
	RecoverNone RecoverResult = iota
	// RecoverCompleted means the target held a cut-short write and was
	// rewritten from the journal.
	RecoverCompleted
	// RecoverDiscarded means the write had already completed, so the journal
	// was only removed.
	RecoverDiscarded
	// RecoverSetAside means the target was never touched by the journaled
	// write (it is not a prefix of the journal). The target is kept and the
	// journal is renamed to journal + ".unapplied" for the user to inspect.
	RecoverSetAside
)

// RecoverReplace completes or discards a journaled in-place write left behind
// by ReplaceFile. An in-place write truncates first and then writes the new
// bytes in order, so a cut-short write leaves a strict prefix of the journal
// (possibly empty). Only that case is rewritten; any other content is never
// overwritten, so a hand edit made after a crash is safe.
func RecoverReplace(path, journal string) (RecoverResult, error) {
	pending, err := os.ReadFile(journal)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RecoverNone, nil
		}
		return RecoverNone, fmt.Errorf("read %s: %w", journal, err)
	}
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return RecoverNone, fmt.Errorf("read %s: %w", path, err)
	}
	switch {
	case bytes.Equal(current, pending):
		_ = os.Remove(journal)
		return RecoverDiscarded, nil
	case len(current) < len(pending) && bytes.HasPrefix(pending, current):
		if err := ReplaceFile(path, pending, ""); err != nil {
			return RecoverNone, fmt.Errorf("finish interrupted write of %s: %w", path, err)
		}
		_ = os.Remove(journal)
		return RecoverCompleted, nil
	default:
		if err := os.Rename(journal, journal+".unapplied"); err != nil {
			return RecoverNone, fmt.Errorf("set aside %s: %w", journal, err)
		}
		return RecoverSetAside, nil
	}
}

// Quarantine renames a file that could not be parsed to
// "<path>.corrupt-<UTC timestamp>" so a fresh start does not overwrite it, and
// returns the new name. A missing file returns "" and no error.
func Quarantine(path string) (string, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	target := fmt.Sprintf("%s.corrupt-%s", path, time.Now().UTC().Format("20060102T150405Z"))
	if err := os.Rename(path, target); err != nil {
		return "", fmt.Errorf("move unreadable %s aside: %w", path, err)
	}
	SyncDir(filepath.Dir(path))
	return target, nil
}

// RemoveStaleTemp deletes temporary files that a killed process left in dir and
// returns how many. Only names made by WriteFileAtomic (".<name>.<random>.tmp")
// and older than age are touched, so a write in progress is safe.
func RemoveStaleTemp(dir string, age time.Duration) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".tmp") {
			continue
		}
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < age {
			continue
		}
		if os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	return removed
}

// ResetDir removes dir and everything in it, then recreates it empty. Staging
// directories use it so files left by a killed run are never picked up.
func ResetDir(dir string, perm os.FileMode) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, perm); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return nil
}

// CopyToFile streams src into path through "<path>.part" and renames it into
// place only after a complete copy, so a cut-off transfer never leaves a
// truncated file under the final name. It is meant for scratch files (staging
// downloads), so it does not fsync: a killed process still leaves either no
// file or a complete one, and staging is cleared after a crash anyway.
func CopyToFile(path string, src io.Reader, perm os.FileMode) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return 0, fmt.Errorf("create directory: %w", err)
	}
	part := path + ".part"
	file, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", part, err)
	}
	n, copyErr := io.Copy(file, src)
	closeErr := file.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(part)
		return n, copyErr
	}
	if err := os.Rename(part, path); err != nil {
		_ = os.Remove(part)
		return n, fmt.Errorf("rename %s: %w", part, err)
	}
	return n, nil
}

// DataDirProblem returns "" when files can be created in the data directory dir,
// which is created if missing. Otherwise it returns a message that says what
// goes wrong because of it, and how to fix wrong ownership.
func DataDirProblem(dir string) string {
	err := probeWrite(dir)
	if err == nil {
		return ""
	}
	if abs, absErr := filepath.Abs(dir); absErr == nil {
		dir = abs
	}
	reason := err
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		reason = pathErr.Err // without the name of the probe file
	}
	problem := fmt.Sprintf("%s is not writable (%v). The app runs, but it can't remember what it synced: "+
		"after a restart every album is checked from scratch and waiting descriptions are lost.", dir, reason)
	if errors.Is(err, os.ErrPermission) {
		problem += fmt.Sprintf(" Make the folder mounted there writable for UID %d, on the host: chown -R %d:%d <data folder> (rootless Podman with keep-id: to your own user)",
			os.Getuid(), os.Getuid(), os.Getgid())
	}
	return problem
}

func probeWrite(dir string) error {
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}
