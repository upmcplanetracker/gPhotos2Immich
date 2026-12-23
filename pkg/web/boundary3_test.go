package web

import (
	"os"
	"path/filepath"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
)

var oneAlbum = []config.GooglePhotosConfig{{URL: "https://photos.app.goo.gl/a", SyncInterval: "2h"}}

// U10: a write that failed halfway leaves an empty config.json and the full
// content in the journal. Saving over it dropped keys and accounts for good.
func TestEmptyConfigWithPendingWriteIsNotReplaced(t *testing.T) {
	dir := t.TempDir()
	path, journal := filepath.Join(dir, "config.json"), filepath.Join(dir, "config.json.pending")
	os.WriteFile(path, nil, 0600)
	os.WriteFile(journal, []byte(`{"apiKey":"secret"}`), 0600)
	old := ConfigJournalPath
	ConfigJournalPath = journal
	defer func() { ConfigJournalPath = old }()
	if _, err := AddAlbumsToConfig(path, oneAlbum); err == nil {
		t.Error("albums were written over an interrupted write")
	}
	if _, _, _, err := readConfigDocument(path); err == nil {
		t.Error("the settings form would replace the file")
	}
	if got, _ := os.ReadFile(path); len(got) != 0 {
		t.Errorf("content = %s", got)
	}
}

// U17: discovery runs this outside a request, where a panic ends the process.
func TestAddAlbumsToNullConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(path, []byte("null"), 0600)
	if added, err := AddAlbumsToConfig(path, oneAlbum); err != nil || len(added) != 1 {
		t.Fatalf("added = %v, err = %v", added, err)
	}
}
