package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/syncback"
	"warreth.dev/gphotos2immich/pkg/upload"
)

// A script that posts one setting must not reset everything else.
func TestSaveConfigKeepsFieldsThatWereNotSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	stored := `{"apiURL":"http://immich/api","apiKey":"k","workers":4,"dataDir":"/srv/data","skipVideos":true,
		"googleUpload":{"enabled":true,"threads":3},"googlePhotos":[{"url":"https://photos.app.goo.gl/a","syncInterval":"2h"}]}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}
	server := NewServer(path)
	post := func(body string) int {
		w := httptest.NewRecorder()
		server.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(body)))
		return w.Code
	}
	if code := post(`{"debug":true}`); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	for _, body := range []string{`null`, `[]`, `"x"`} {
		if code := post(body); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", body, code)
		}
	}
	data, _ := os.ReadFile(path)
	var cfg config.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Debug || cfg.ApiURL != "http://immich/api" || cfg.Workers != 4 || cfg.DataDir != "/srv/data" || !cfg.SkipVideos ||
		cfg.GoogleUpload.Threads != 3 || !cfg.GoogleUpload.Enabled || len(cfg.GooglePhotos) != 1 {
		t.Fatalf("config = %s", data)
	}
	// An empty list that was sent is a deletion.
	if code := post(`{"googlePhotos":[]}`); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	data, _ = os.ReadFile(path)
	cfg = config.Config{}
	json.Unmarshal(data, &cfg)
	if len(cfg.GooglePhotos) != 0 {
		t.Fatalf("albums = %+v", cfg.GooglePhotos)
	}
}

// An empty secret must not turn the login off.
func TestEmptyPasswordFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pw")
	t.Setenv("WEBUI_PASSWORD_FILE", path)
	for content, ok := range map[string]bool{"": false, "\n": false, "  \r\n": false, "secret\n": true} {
		os.WriteFile(path, []byte(content), 0600)
		sec, err := SecurityFromEnv()
		if (err == nil) != ok || (ok && sec.Password != "secret") {
			t.Errorf("%q: password = %q err = %v", content, sec.Password, err)
		}
	}
}

type ctxUploader struct{ err error }

func (c *ctxUploader) SyncAlbum(ctx context.Context, _ upload.AlbumMapping) (upload.Summary, error) {
	c.err = ctx.Err()
	return upload.Summary{}, nil
}

// Closing the browser tab must not kill a running upload.
func TestManualUploadOutlivesTheRequest(t *testing.T) {
	server, google, _, _ := newSyncbackServer(t)
	uploader := &ctxUploader{}
	server.SetSyncBack(syncback.New(syncback.Options{
		Google: google, Uploader: uploader,
		Resolver: stubResolver{info: syncback.AlbumInfo{MediaKey: "K"}},
	}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/google/upload", strings.NewReader(`{"albumIndex":0,"mediaKey":"K"}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	server.handleGoogleUpload(w, req)
	if w.Code != http.StatusOK || uploader.err != nil {
		t.Fatalf("status = %d ctx err = %v body = %s", w.Code, uploader.err, w.Body)
	}
}
