package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
)

// fakeImmichForAlbum is an Immich server with one empty library. It records
// which API key made each call.
type fakeImmichForAlbum struct {
	mu   sync.Mutex
	keys map[string][]string // "METHOD path" -> keys
}

func (f *fakeImmichForAlbum) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if f.keys == nil {
		f.keys = map[string][]string{}
	}
	f.keys[r.Method+" "+r.URL.Path] = append(f.keys[r.Method+" "+r.URL.Path], r.Header.Get("x-api-key"))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/photo=d":
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 16, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1})
	case r.Method == http.MethodGet && r.URL.Path == "/albums":
		w.Write([]byte(`[]`))
	case r.Method == http.MethodPost && r.URL.Path == "/albums":
		w.Write([]byte(`{"id":"album-b","albumName":"Trip"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/albums/album-b":
		w.Write([]byte(`{"id":"album-b","albumName":"Trip","assets":[]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/search/metadata":
		w.Write([]byte(`{"assets":{"items":[],"nextPage":null}}`))
	case r.Method == http.MethodPost && r.URL.Path == "/assets":
		w.Write([]byte(`{"id":"asset-1","status":"created"}`))
	case r.Method == http.MethodPut && r.URL.Path == "/albums/album-b/assets":
		w.Write([]byte(`[]`))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeImmichForAlbum) keysFor(call string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys[call]...)
}

func stubScrape(t *testing.T, album *googlephotos.Album, err error) {
	t.Helper()
	old := scrapeAlbum
	scrapeAlbum = func(context.Context, *googlephotos.Client, string) (*googlephotos.Album, error) {
		return album, err
	}
	t.Cleanup(func() { scrapeAlbum = old })
}

// An album mapped to another Immich account must be imported entirely with
// that account's key: before, uploads and album adds used the primary key, so
// the photos landed in the wrong library and never reached the album.
func TestProcessAlbumUsesTheAlbumsOwnAccount(t *testing.T) {
	fake := &fakeImmichForAlbum{}
	server := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer server.Close()

	cfg := &config.Config{
		ApiURL:  server.URL,
		DataDir: t.TempDir(),
		Accounts: []config.AccountMapping{
			{ID: "main", ImmichUserID: "u1", ImmichAPIKey: "primary-key"},
			{ID: "other", ImmichUserID: "u2", ImmichAPIKey: "other-key"},
		},
		DefaultImportAccount: "main",
		Workers:              1,
	}
	application, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: []googlephotos.Photo{{ID: "p1", URL: server.URL + "/photo"}}}, nil)

	entry := config.GooglePhotosConfig{URL: "https://photos.app.goo.gl/x", ImmichAccountID: "other"}
	result := application.processAlbum(context.Background(), entry, newCycle(application, nil, nil, nil))
	if result.Err != nil || result.Added != 1 {
		t.Fatalf("result = %+v", result)
	}
	for _, call := range []string{"GET /albums", "POST /albums", "POST /assets", "PUT /albums/album-b/assets"} {
		keys := fake.keysFor(call)
		if len(keys) == 0 {
			t.Fatalf("%s was not called", call)
		}
		for _, key := range keys {
			if key != "other-key" {
				t.Fatalf("%s used key %q, want the album account's key", call, key)
			}
		}
	}
	if _, ok := application.State.Get("acct:u2/gp_p1"); !ok {
		t.Fatal("dedup entry must be stored under the account namespace")
	}
	if _, ok := application.State.Get("gp_p1"); ok {
		t.Fatal("dedup entry leaked into the primary namespace")
	}

	// The description update is persisted with the account, so it is written
	// with the right key even after a restart.
	pending := application.pending.list()
	if len(pending) != 1 || pending[0].AssetID != "asset-1" || pending[0].Account != "other" {
		t.Fatalf("pending = %+v", pending)
	}
}

func TestProcessAlbumReportsIncompleteAlbum(t *testing.T) {
	fake := &fakeImmichForAlbum{}
	server := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer server.Close()
	application := newTestApp(t, server.URL)
	application.Cfg.Workers = 1
	incomplete := errors.New("album page 2 could not be read")
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: []googlephotos.Photo{{ID: "p1", URL: server.URL + "/photo"}}, Incomplete: incomplete}, nil)

	entry := config.GooglePhotosConfig{URL: "https://photos.app.goo.gl/x"}
	result := application.processAlbum(context.Background(), entry, newCycle(application, nil, nil, nil))
	if !errors.Is(result.Err, incomplete) {
		t.Fatalf("result = %+v, want the album reported as failed", result)
	}
	if result.Added != 1 {
		t.Fatalf("added = %d, the items that were read must still be imported", result.Added)
	}
}

func TestPendingDescriptionsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-descriptions.json")
	first := &pendingDescriptions{path: path, items: map[string]pendingDescription{}}
	item := pendingDescription{AssetID: "a1", Account: "other", Description: "Source Album: Trip", WaitForMetadata: true, Force: true}
	first.add(item)
	if err := first.save(); err != nil {
		t.Fatal(err)
	}

	second := &pendingDescriptions{path: path, items: map[string]pendingDescription{}}
	if _, err := second.load(); err != nil {
		t.Fatal(err)
	}
	if got := second.list(); len(got) != 1 || got[0] != item {
		t.Fatalf("reloaded = %+v", got)
	}
	second.done(item)
	if err := second.save(); err != nil {
		t.Fatal(err)
	}
	third := &pendingDescriptions{path: path, items: map[string]pendingDescription{}}
	third.load()
	if len(third.list()) != 0 {
		t.Fatal("applied update came back after a restart")
	}
}

func TestApplyDescriptionUpdateUsesAccountKeyAndReportsDone(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("x-api-key"))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/gone") {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"id":"a1","hasMetadata":true}`))
	}))
	defer server.Close()
	application, err := New(&config.Config{
		ApiURL: server.URL, DataDir: t.TempDir(),
		Accounts:             []config.AccountMapping{{ID: "main", ImmichAPIKey: "primary-key"}, {ID: "other", ImmichAPIKey: "other-key"}},
		DefaultImportAccount: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !application.applyDescriptionUpdate(context.Background(), descriptionUpdate{assetID: "a1", description: "d", force: true, account: "other"}) {
		t.Fatal("successful update must report done")
	}
	for _, key := range keys {
		if key != "other-key" {
			t.Fatalf("used key %q", key)
		}
	}
	if !application.applyDescriptionUpdate(context.Background(), descriptionUpdate{assetID: "gone", description: "d", force: true}) {
		t.Fatal("a deleted asset can never be updated; the record must be dropped")
	}
}
