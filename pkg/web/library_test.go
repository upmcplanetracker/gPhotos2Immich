package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
)

func writeLibraryConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readLibraryConfig(t *testing.T, path string) config.Config {
	t.Helper()
	cfg, err := config.ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return *cfg
}

var testLibrary = []gphotosweb.Album{
	{Key: "K1", Title: "Linked", ShareURL: "https://photos.app.goo.gl/one", Shared: true},
	{Key: "K2", Title: "Private"},
	{Key: "K3", Title: "Manual", ShareURL: "https://photos.app.goo.gl/manual"},
}

func newLibraryServer(t *testing.T, path string, calls *int32) *Server {
	t.Helper()
	s := NewServer(path)
	s.LibraryLister = func(_ context.Context, cookies string) ([]gphotosweb.Album, error) {
		if calls != nil {
			atomic.AddInt32(calls, 1)
		}
		return testLibrary, nil
	}
	return s
}

func TestLibraryAlbumsMarksPrivateAndConfigured(t *testing.T) {
	path := writeLibraryConfig(t, `{"apiURL":"http://i/api","apiKey":"k","googlePhotos":[{"url":"https://photos.app.goo.gl/manual"}]}`)
	var calls int32
	s := newLibraryServer(t, path, &calls)

	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		s.handleLibraryAlbums(w, httptest.NewRequest(http.MethodGet, "/api/google/library/albums", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var resp struct{ Albums []LibraryAlbum }
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		got := map[string]LibraryAlbum{}
		for _, a := range resp.Albums {
			got[a.Key] = a
		}
		if got["K1"].Private || got["K1"].InSyncList {
			t.Fatalf("K1 = %+v", got["K1"])
		}
		if !got["K2"].Private {
			t.Fatalf("K2 should be private: %+v", got["K2"])
		}
		if !got["K3"].InSyncList {
			t.Fatalf("K3 matches a manual URL and should be in the sync list: %+v", got["K3"])
		}
	}
	if calls != 1 {
		t.Fatalf("second request should use the cache, lister called %d times", calls)
	}
	w := httptest.NewRecorder()
	s.handleLibraryAlbums(w, httptest.NewRequest(http.MethodGet, "/api/google/library/albums?refresh=1", nil))
	if calls != 2 {
		t.Fatalf("refresh=1 should bypass the cache, lister called %d times", calls)
	}
}

func TestLibraryAlbumsReportsSessionError(t *testing.T) {
	path := writeLibraryConfig(t, `{}`)
	s := NewServer(path)
	s.LibraryLister = func(context.Context, string) ([]gphotosweb.Album, error) {
		return nil, errors.New(gphotosweb.ErrSessionExpired)
	}
	w := httptest.NewRecorder()
	s.handleLibraryAlbums(w, httptest.NewRequest(http.MethodGet, "/api/google/library/albums", nil))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "expired") {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
}

func TestLibraryAddAppendsLinkedAndPrivateEntries(t *testing.T) {
	path := writeLibraryConfig(t, `{"apiURL":"http://i/api","apiKey":"k","custom":"kept","googlePhotos":[]}`)
	s := newLibraryServer(t, path, nil)
	changed := make(chan struct{}, 1)
	s.OnConfigChange = func() { changed <- struct{}{} }

	body := `{"account":"","keys":["K1","K2"],"syncInterval":"6h"}`
	w := httptest.NewRecorder()
	s.handleLibraryAdd(w, httptest.NewRequest(http.MethodPost, "/api/google/library/add", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	<-changed

	cfg := readLibraryConfig(t, path)
	if len(cfg.GooglePhotos) != 2 {
		t.Fatalf("albums = %+v", cfg.GooglePhotos)
	}
	linked, private := cfg.GooglePhotos[0], cfg.GooglePhotos[1]
	if linked.URL != "https://photos.app.goo.gl/one" || linked.GoogleAlbumKey != "K1" || linked.Source != "picker" || linked.SyncInterval != "6h" || linked.AlbumName != "Linked" {
		t.Fatalf("linked = %+v", linked)
	}
	if !private.IsPrivate() || private.GoogleAlbumKey != "K2" {
		t.Fatalf("private = %+v", private)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"custom": "kept"`) {
		t.Fatalf("unknown fields must be preserved: %s", raw)
	}

	// Adding the same albums again is a no-op.
	w = httptest.NewRecorder()
	s.handleLibraryAdd(w, httptest.NewRequest(http.MethodPost, "/api/google/library/add", strings.NewReader(body)))
	if !strings.Contains(w.Body.String(), `"added":0`) {
		t.Fatalf("second add = %s", w.Body.String())
	}
}

func TestLibraryAddRejectsUnknownKeysAndBadInterval(t *testing.T) {
	path := writeLibraryConfig(t, `{"googlePhotos":[]}`)
	s := newLibraryServer(t, path, nil)
	for _, body := range []string{
		`{"keys":["nope"]}`,
		`{"keys":["K1"],"syncInterval":"soon"}`,
		`{"keys":[]}`,
	} {
		w := httptest.NewRecorder()
		s.handleLibraryAdd(w, httptest.NewRequest(http.MethodPost, "/api/google/library/add", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", body, w.Code)
		}
	}
}

func TestSaveConfigKeepsAlbumsAddedWhileThePageWasOpen(t *testing.T) {
	path := writeLibraryConfig(t, `{"apiURL":"http://i/api","apiKey":"k","googlePhotos":[
		{"url":"https://photos.app.goo.gl/manual"},
		{"url":"https://photos.app.goo.gl/auto","googleAlbumKey":"A1","source":"auto"},
		{"googleAlbumKey":"P1","source":"picker","albumName":"Private"}
	]}`)
	s := NewServer(path)

	// A stale page only knows the manual album and removes nothing.
	post := func(body string) {
		w := httptest.NewRecorder()
		s.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config", bytes.NewReader([]byte(body))))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
	}
	post(`{"apiURL":"http://i/api","googlePhotos":[{"url":"https://photos.app.goo.gl/manual"}]}`)
	if got := len(readLibraryConfig(t, path).GooglePhotos); got != 3 {
		t.Fatalf("stale save dropped keyed albums, have %d", got)
	}

	// Removing a keyed row is explicit.
	post(`{"apiURL":"http://i/api","removedAlbumKeys":["A1"],"googlePhotos":[{"url":"https://photos.app.goo.gl/manual"}]}`)
	cfg := readLibraryConfig(t, path)
	if len(cfg.GooglePhotos) != 2 || cfg.GooglePhotos[1].GoogleAlbumKey != "P1" {
		t.Fatalf("after removal = %+v", cfg.GooglePhotos)
	}

	// Manual rows still follow the submitted list.
	post(`{"apiURL":"http://i/api","googlePhotos":[]}`)
	cfg = readLibraryConfig(t, path)
	if len(cfg.GooglePhotos) != 1 || cfg.GooglePhotos[0].GoogleAlbumKey != "P1" {
		t.Fatalf("manual row should be removable, got %+v", cfg.GooglePhotos)
	}
}

func TestSaveConfigAlbumDiscoveryMerge(t *testing.T) {
	path := writeLibraryConfig(t, `{"apiURL":"http://i/api","apiKey":"k","albumDiscovery":{"enabled":true,"interval":"2h"},"googlePhotos":[]}`)
	s := NewServer(path)
	w := httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"apiURL":"http://i/api","googlePhotos":[]}`)))
	if cfg := readLibraryConfig(t, path); !cfg.AlbumDiscovery.Enabled || cfg.AlbumDiscovery.Interval != "2h" {
		t.Fatalf("omitted block must be kept: %+v", cfg.AlbumDiscovery)
	}
	w = httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"apiURL":"http://i/api","albumDiscovery":{"enabled":false},"googlePhotos":[]}`)))
	if cfg := readLibraryConfig(t, path); cfg.AlbumDiscovery.Enabled {
		t.Fatalf("submitted block must replace: %+v", cfg.AlbumDiscovery)
	}
	w = httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"apiURL":"http://i/api","albumDiscovery":{"interval":"x"},"googlePhotos":[]}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid interval should be rejected, got %d", w.Code)
	}
}

func TestAddAlbumsToConfigCreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	added, err := AddAlbumsToConfig(path, []config.GooglePhotosConfig{{URL: "u", GoogleAlbumKey: "K", Source: "auto"}})
	if err != nil || len(added) != 1 {
		t.Fatalf("added=%v err=%v", added, err)
	}
	if _, err := AddAlbumsToConfig(path, []config.GooglePhotosConfig{{GoogleAlbumKey: "K"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Count(string(raw), `"googleAlbumKey"`) != 1 {
		t.Fatalf("duplicate by key must be skipped: %s", raw)
	}
}
