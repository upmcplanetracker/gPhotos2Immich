package upload

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDropsNullEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upload-state.json")
	content := `{"version":2,"albums":{"a":null,"b":{"assets":{"x":null,"y":{"status":"uploaded","googleMediaKey":"k","addedToAlbum":true}}},"c":{"assets":null}}}`
	os.WriteFile(path, []byte(content), 0644)
	s := NewState(path)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	// Each of these dereferenced a nil entry before.
	s.Album("a")
	s.Set("c", "z", AssetState{Status: "uploaded"})
	if up, _, _ := s.AlbumSummary("b"); up != 1 {
		t.Fatalf("uploaded = %d", up)
	}
	if pending := s.PendingAlbumAdds("b"); len(pending) != 0 {
		t.Fatalf("pending = %v", pending)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
}

func TestSharedStateQuarantinesCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upload-state.json")
	os.WriteFile(path, []byte(`{"version":2,"albums":{"a":`), 0644)
	s, moved, err := SharedState(path)
	if err == nil || moved == "" {
		t.Fatalf("moved = %q, err = %v", moved, err)
	}
	if _, statErr := os.Stat(moved); statErr != nil {
		t.Fatalf("quarantined file missing: %v", statErr)
	}
	s.Set("a", "x", AssetState{Status: "uploaded"})
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	same, _, err := SharedState(path)
	if err != nil || same != s {
		t.Fatalf("SharedState must return the same instance, err = %v", err)
	}
}
