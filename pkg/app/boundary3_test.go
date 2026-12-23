package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/notify"
)

// U1: an album renamed in Google or in Immich keeps its Immich album. Matching
// by name alone made a second album and put every photo into it.
func TestRenamedAlbumKeepsItsImmichAlbum(t *testing.T) {
	created := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/albums" {
			created++
			fmt.Fprintf(w, `{"id":"new-%d","albumName":"x"}`, created)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	app := newTestApp(t, server.URL)
	scope := accountScope{client: app.Client}
	resolve := func(ac config.GooglePhotosConfig, title string, albums ...immich.Album) string {
		t.Helper()
		id, err := app.resolveAlbumID(context.Background(), ac, title, newCycle(app, albums, nil, nil), scope, app.Logger)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	entry := config.GooglePhotosConfig{URL: "https://l/x"}
	if id := resolve(entry, "Trip", immich.Album{Id: "al", AlbumName: "Trip"}); id != "al" {
		t.Fatalf("id = %q", id)
	}
	if id := resolve(entry, "Trip 2024", immich.Album{Id: "al", AlbumName: "Trip"}); id != "al" {
		t.Errorf("after a rename in Google: id = %q, want al", id)
	}
	if id := resolve(entry, "Trip", immich.Album{Id: "al", AlbumName: "Our trip"}); id != "al" {
		t.Errorf("after a rename in Immich: id = %q, want al", id)
	}
	// Deleted in Immich: back to matching by name.
	if id := resolve(entry, "Trip", immich.Album{Id: "b", AlbumName: "Trip"}); id != "b" {
		t.Errorf("after a deletion: id = %q, want b", id)
	}
	// Another name in the configuration is a request for another album.
	named := entry
	named.AlbumName = "Holidays"
	if id := resolve(named, "Holidays", immich.Album{Id: "b", AlbumName: "Trip"}, immich.Album{Id: "h", AlbumName: "Holidays"}); id != "h" {
		t.Errorf("after a configured rename: id = %q, want h", id)
	}
}

// U6: killed after the upload, before the state was saved. The next sync finds
// the photo in Immich, where it has no description.
func TestDescriptionOfAnInterruptedUploadIsWritten(t *testing.T) {
	site, server, app := newSite(t)
	site.media["/p=d"] = jpeg
	index := immich.NewAssetIndex()
	for id, description := range map[string]string{"lost": "", "mine": "My caption", "known": ""} {
		index.Add(id, "gp_"+id+".jpg", "IMAGE", "")
		index.Descriptions[id] = description
	}
	app.State.Set("gp_known", "known") // recorded: its empty description is the user's choice
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: []googlephotos.Photo{
		{ID: "lost", URL: server.URL + "/p"}, {ID: "mine", URL: server.URL + "/p"}, {ID: "known", URL: server.URL + "/p"},
	}}, nil)
	cycle := newCycle(app, []immich.Album{{Id: "al", AlbumName: "Trip"}}, nil, index)
	app.processAlbum(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"}, cycle)
	pending := app.pending.list()
	if len(pending) != 1 || pending[0].AssetID != "lost" || pending[0].Force {
		t.Fatalf("queued = %+v, want only the asset that never got its description", pending)
	}
}

// U8: the queue is written first, also on shutdown and when writing it fails.
func TestDedupStateIsNotSavedWithoutTheDescriptionQueue(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	dir := app.Cfg.DataDir
	app.queueDescription(descriptionUpdate{assetID: "a", description: "d"})
	app.State.Set("gp_a", "a")
	if err := os.MkdirAll(filepath.Join(dir, "pending-descriptions.json", "in-the-way"), 0755); err != nil {
		t.Fatal(err)
	}
	app.saveProgress(app.Logger)
	_ = (importState{SyncState: app.State, pending: app.pending}).Save()
	app.Shutdown()
	if _, err := os.Stat(filepath.Join(dir, "sync-state.json")); err == nil {
		t.Fatal("dedup state saved although its descriptions could not be")
	}
	os.RemoveAll(filepath.Join(dir, "pending-descriptions.json"))
	app.Shutdown()
	pending, err1 := os.Stat(filepath.Join(dir, "pending-descriptions.json"))
	state, err2 := os.Stat(filepath.Join(dir, "sync-state.json"))
	if err1 != nil || err2 != nil || pending.ModTime().After(state.ModTime()) {
		t.Fatalf("pending %v (%v), state %v (%v)", pending, err1, state, err2)
	}
}

// U18: an album whose import owner was deleted must not go to somebody else.
func TestAlbumOfAnUnknownAccountIsNotImportedIntoThePrimaryLibrary(t *testing.T) {
	site, server, app := newSite(t)
	site.media["/p=d"] = jpeg
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: []googlephotos.Photo{{ID: "p", URL: server.URL + "/p"}}}, nil)
	run := func(ac config.GooglePhotosConfig) albumRunResult {
		return app.processAlbum(context.Background(), ac, newCycle(app, []immich.Album{{Id: "al", AlbumName: "Trip"}}, nil, nil))
	}
	app.Cfg.Accounts = []config.AccountMapping{{ID: "main", ImmichUserID: "u1", ImmichAPIKey: "test-key"}}
	app.ImmichUserID = "u-primary"
	for _, ac := range []config.GooglePhotosConfig{
		{URL: "https://l/x", ImmichAccountID: "deleted"}, {GoogleAlbumKey: "K", ImmichAccountID: "deleted"},
	} {
		if result := run(ac); result.Err == nil || !strings.Contains(result.Err.Error(), "account") {
			t.Errorf("result = %+v, want an error", result)
		}
	}
	if n := site.count("POST /assets"); n != 0 {
		t.Fatalf("%d uploads into the wrong library", n)
	}
	// The documented forms keep working.
	for _, id := range []string{"", "main", "U1", "u-primary"} {
		if result := run(config.GooglePhotosConfig{URL: "https://l/x", ImmichAccountID: id}); result.Err != nil {
			t.Errorf("account %q: %v", id, result.Err)
		}
	}
}

// U14: files of an interrupted run whose album is gone are never reset by a
// later run of that album.
func TestStagingLeftoversAreRemovedAtStart(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"private-staging/private-K", "upload-staging/al"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(path, "video.mp4"), []byte("x"), 0644)
	}
	cfg := &config.Config{ApiKey: "k", ApiURL: "http://immich.test", DataDir: dir}
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"private-staging", "upload-staging"} {
		if left, _ := os.ReadDir(filepath.Join(dir, name)); len(left) != 0 {
			t.Errorf("%s still holds %v", name, left)
		}
	}
	// A manual upload may outlive the app it was started from: a rebuild must
	// not pull its files away.
	running := filepath.Join(dir, "upload-staging", "running")
	os.MkdirAll(running, 0755)
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(running); err != nil {
		t.Error("a config reload removed the files of a running upload")
	}
}

// recorder is an Immich that records the notifications it gets.
type recorder struct {
	mu    sync.Mutex
	texts []string
	fail  bool
}

func (r *recorder) CreateNotification(_ context.Context, n immich.Notification) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return errors.New("down")
	}
	r.texts = append(r.texts, n.Title+": "+n.Description)
	return nil
}

func notifyingApp(t *testing.T) (*App, *recorder) {
	t.Helper()
	app := newTestApp(t, "http://immich.test")
	rec := &recorder{}
	app.Notifier = notify.New(rec, config.NotificationsConfig{Immich: true, OnSyncFailed: true}, app.Logger)
	app.Notifier.SetImmichTarget(rec, "u")
	app.SyncBack = NewSyncBack(app.Cfg, app.State, app.Logger, app.Notifier, nil)
	return app, rec
}

// U9: a scheduled upload that fails before its first file only logged it, so an
// expired browser session went unnoticed.
func TestUploadThatCannotStartIsNotified(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "changed") }))
	defer page.Close()
	app, rec := notifyingApp(t)
	cfg := *app.Cfg
	cfg.GooglePhotos = []config.GooglePhotosConfig{{URL: page.URL, ImmichAlbumID: "al", UploadToGoogle: true}}
	for range 3 { // every 15 minutes
		if _, err := app.SyncBack.SyncAlbum(context.Background(), &cfg, 0, ""); err == nil {
			t.Fatal("expected an error")
		}
	}
	if len(rec.texts) != 1 {
		t.Fatalf("notifications = %q, want one", rec.texts)
	}
}

func TestPendingFileIsValidJSON(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	app.queueDescription(descriptionUpdate{assetID: "a", description: "d"})
	app.Shutdown()
	data, _ := os.ReadFile(filepath.Join(app.Cfg.DataDir, "pending-descriptions.json"))
	if !json.Valid(data) {
		t.Fatalf("%s", data)
	}
}
