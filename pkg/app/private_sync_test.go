package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/privateimport"
	"warreth.dev/gphotos2immich/pkg/state"
)

type fakePrivateWeb struct {
	items   []gphotosweb.MediaItem
	listErr error
}

func (f *fakePrivateWeb) ListAlbums(context.Context) ([]gphotosweb.Album, error) { return nil, nil }

func (f *fakePrivateWeb) ListAlbumItems(context.Context, string) ([]gphotosweb.MediaItem, error) {
	return f.items, f.listErr
}

func (f *fakePrivateWeb) DownloadMediaToFile(_ context.Context, key, dest string) (gphotosweb.MediaInfo, error) {
	if key == "bad" {
		return gphotosweb.MediaInfo{}, errors.New("download failed")
	}
	if err := os.WriteFile(dest, []byte("jpeg"), 0600); err != nil {
		return gphotosweb.MediaInfo{}, err
	}
	return gphotosweb.MediaInfo{Key: key, Filename: key + ".jpg", TakenAt: time.Unix(1700000000, 0)}, nil
}

type fakePrivateImmich struct{ added []string }

func (f *fakePrivateImmich) CreateAlbum(context.Context, string) (*immich.Album, error) {
	return &immich.Album{Id: "new-album"}, nil
}

func (f *fakePrivateImmich) AddAssetsToAlbum(_ context.Context, _ string, ids []string) error {
	f.added = append(f.added, ids...)
	return nil
}

func (f *fakePrivateImmich) UploadAssetFromFile(_ context.Context, _ string, filename string, _ time.Time, _ string) (string, bool, error) {
	return "asset-" + filename, false, nil
}

func TestRunPrivateImportCountsAndSkipsOnRerun(t *testing.T) {
	dir := t.TempDir()
	st := state.New(filepath.Join(dir, "state.json"))
	web := &fakePrivateWeb{items: []gphotosweb.MediaItem{{Key: "a"}, {Key: "b"}, {Key: "bad"}}}
	target := &fakePrivateImmich{}
	service := &privateimport.Service{Web: web, Immich: target, State: st, StagingRoot: dir}
	req := privateimport.Request{AlbumKey: "K", AlbumTitle: "Trip", ImmichAlbumID: "album-1"}

	first := runPrivateImport(context.Background(), service, req)
	if first.Err != nil {
		t.Fatalf("unexpected error: %v", first.Err)
	}
	if first.Added != 2 || first.Failed != 1 || first.Skipped != 0 || first.Album != "Trip" {
		t.Fatalf("first run = %+v", first)
	}
	second := runPrivateImport(context.Background(), service, req)
	if second.Added != 0 || second.Skipped != 2 || second.Failed != 1 {
		t.Fatalf("second run should skip imported items, got %+v", second)
	}
}

func TestRunPrivateImportReportsListError(t *testing.T) {
	dir := t.TempDir()
	service := &privateimport.Service{
		Web:         &fakePrivateWeb{listErr: gphotosweb.ErrNoSession},
		Immich:      &fakePrivateImmich{},
		State:       state.New(filepath.Join(dir, "state.json")),
		StagingRoot: dir,
	}
	result := runPrivateImport(context.Background(), service, privateimport.Request{AlbumKey: "K", AlbumTitle: "T", ImmichAlbumID: "x"})
	if result.Err == nil || !strings.Contains(result.Err.Error(), "private album import") {
		t.Fatalf("expected wrapped error, got %+v", result)
	}
}

func TestProcessAlbumRoutesPrivateEntries(t *testing.T) {
	// Immich rejects album creation immediately so the test does not wait on
	// connection retries.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"rejected"}`, http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	cfg := &config.Config{
		ApiKey:  "k",
		ApiURL:  server.URL + "/api",
		DataDir: t.TempDir(),
		Accounts: []config.AccountMapping{
			{ID: "main", ImmichUserID: "u1", ImmichAPIKey: "k", WebCookiesFile: "./data/main.txt"},
			{ID: "other", ImmichUserID: "u2", GoogleEmail: "o@example.com"},
		},
		DefaultImportAccount: "main",
	}
	application, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var gotPath string
	old := webSourceFor
	webSourceFor = func(path string) privateimport.WebSource {
		gotPath = path
		return &fakePrivateWeb{listErr: errors.New("listing stopped")}
	}
	t.Cleanup(func() { webSourceFor = old })

	// An existing Immich album with the same name is used, so the run reaches
	// the Google listing instead of creating an album.
	entry := config.GooglePhotosConfig{GoogleAlbumKey: "K", AlbumName: "Trip", ImmichAccountID: "other"}
	result := application.processAlbum(context.Background(), entry, newCycle(application, []immich.Album{{Id: "a1", AlbumName: "trip"}}, nil, nil))
	if gotPath != "./data/gphotos-web-cookies-other.txt" {
		t.Fatalf("cookies path = %q", gotPath)
	}
	if result.Err == nil || !strings.Contains(result.Err.Error(), "listing stopped") {
		t.Fatalf("expected listing error, got %+v", result)
	}

	// Without a matching album the service tries to create one first.
	result = application.processAlbum(context.Background(), entry, newCycle(application, nil, nil, nil))
	if result.Err == nil || !strings.Contains(result.Err.Error(), "create Immich album") {
		t.Fatalf("expected album creation attempt, got %+v", result)
	}
}
