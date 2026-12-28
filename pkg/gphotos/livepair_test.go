package gphotos

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestIsLivePair(t *testing.T) {
	const id = "1A2B3C4D-0000-4000-8000-00000000000F"
	const markers = "com.apple.quicktime.content.identifier com.apple.quicktime.still-image-time "
	padding := func(n int) string { return string(bytes.Repeat([]byte{'x'}, n)) }
	for name, tt := range map[string]struct {
		still, video string
		want         bool
	}{
		"pair":                   {"exif " + id, markers + id, true},
		"other case":             {"exif " + id, markers + "1a2b3c4d-0000-4000-8000-00000000000f", true},
		"id across two chunks":   {padding(scanChunk+20) + id + padding(scanChunk), markers + id, true},
		"id at the very end":     {padding(2*scanChunk) + id, markers + id, true},
		"android motion photo":   {"exif", "ftyp mp42", false},
		"other photo":            {"exif 99999999-0000-4000-8000-00000000000F", markers + id, false},
		"no still image time":    {"exif " + id, "com.apple.quicktime.content.identifier " + id, false},
		"markers without any id": {"exif " + id, markers, false},
		"empty files":            {"", "", false},
	} {
		dir := t.TempDir()
		still, video := filepath.Join(dir, "a.heic"), filepath.Join(dir, "a.mov")
		if os.WriteFile(still, []byte(tt.still), 0600) != nil || os.WriteFile(video, []byte(tt.video), 0600) != nil {
			t.Fatal("write files")
		}
		if got, err := IsLivePair(still, video); err != nil || got != tt.want {
			t.Errorf("%s: got %v, %v; want %v", name, got, err, tt.want)
		}
	}
	if _, err := IsLivePair("missing", "missing"); err == nil {
		t.Error("missing files gave no error")
	}
}
