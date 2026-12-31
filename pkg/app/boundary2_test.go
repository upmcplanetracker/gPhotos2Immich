package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// fakeSite serves both Immich and the media. Tests set the hooks they need.
type fakeSite struct {
	mu        sync.Mutex
	requests  []string
	addResult func(ids []string) (int, string)
	upload    func(name string) (int, string)
	media     map[string]http.HandlerFunc // path -> handler
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	f.requests = append(f.requests, call)
	if h, ok := f.media[r.URL.Path]; ok {
		h(w, r)
		return
	}
	switch call {
	case "GET /albums":
		io.WriteString(w, `[{"id":"al","albumName":"Trip"}]`)
	case "GET /albums/al":
		io.WriteString(w, `{"id":"al","albumName":"Trip"}`)
	case "POST /search/metadata":
		io.WriteString(w, `{"assets":{"items":[]}}`)
	case "POST /assets":
		_, header, err := r.FormFile("assetData")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		status, body := 201, fmt.Sprintf(`{"id":"id-%s","status":"created"}`, header.Filename)
		if f.upload != nil {
			if s, b := f.upload(header.Filename); s != 0 {
				status, body = s, b
			}
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	case "PUT /albums/al/assets":
		var body struct{ Ids []string }
		json.NewDecoder(r.Body).Decode(&body)
		status, out := 200, `[]`
		if f.addResult != nil {
			status, out = f.addResult(body.Ids)
		}
		w.WriteHeader(status)
		io.WriteString(w, out)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeSite) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r == call {
			n++
		}
	}
	return n
}

func jpeg(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 16, 'J', 'F', 'I', 'F', 0, 1})
}

func newSite(t *testing.T) (*fakeSite, *httptest.Server, *App) {
	t.Helper()
	site := &fakeSite{media: map[string]http.HandlerFunc{}}
	server := httptest.NewServer(site)
	t.Cleanup(server.Close)
	app := newTestApp(t, server.URL)
	app.spoolDir = t.TempDir()
	return site, server, app
}

func (f *fakeSite) sync(t *testing.T, app *App, photos ...googlephotos.Photo) albumRunResult {
	t.Helper()
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: photos}, nil)
	albums := []immich.Album{{Id: "al", AlbumName: "Trip"}}
	return app.processAlbum(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"}, newCycle(app, albums, nil, nil))
}

// Uploaded photos that never reach the album must fail the album, and an item
// deleted in Immich must not.
func TestAlbumAddFailuresAreReported(t *testing.T) {
	site, server, app := newSite(t)
	site.media["/p1=d"] = jpeg
	photo := googlephotos.Photo{ID: "p1", URL: server.URL + "/p1"}
	site.addResult = func(ids []string) (int, string) {
		return 200, fmt.Sprintf(`[{"id":%q,"success":false,"error":"no_permission"}]`, ids[0])
	}
	if result := site.sync(t, app, photo); result.Err == nil || result.Added != 1 {
		t.Fatalf("result = %+v, want the failed album add reported", result)
	}
	// The photo is now known; Immich refusing it means it was deleted.
	if result := site.sync(t, app, photo); result.Err != nil || result.Skipped != 1 {
		t.Fatalf("result = %+v", result)
	}
}

// A batch that could not be added is sent again with the next one.
func TestFailedAlbumBatchIsSentAgain(t *testing.T) {
	site, server, app := newSite(t)
	site.media["/p=d"] = jpeg
	var photos []googlephotos.Photo
	for i := range 20 {
		photos = append(photos, googlephotos.Photo{ID: fmt.Sprintf("p%02d", i), URL: server.URL + "/p"})
	}
	calls := 0
	added := map[string]bool{}
	site.addResult = func(ids []string) (int, string) {
		if calls++; calls == 1 {
			return 400, `{"message":"no"}`
		}
		for _, id := range ids {
			added[id] = true
		}
		return 200, `[]`
	}
	if result := site.sync(t, app, photos...); result.Err != nil || len(added) != 20 {
		t.Fatalf("result = %+v, added %d of 20", result, len(added))
	}
}

func video(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte("\x00\x00\x00\x10ftypisom\x00\x00\x00\x00" + strings.Repeat(name, 1000)))
	}
}

func TestVideoItem(t *testing.T) {
	site, server, app := newSite(t)
	site.media["/v=dv"] = video("v")
	photo := googlephotos.Photo{ID: "v", URL: server.URL + "/v", IsVideo: true}

	app.Cfg.SkipVideos = true
	if result := site.sync(t, app, photo); result.Skipped != 1 || site.count("GET /v=dv") != 0 {
		t.Fatalf("result = %+v; a skipped video must not be downloaded", result)
	}
	app.Cfg.SkipVideos = false
	if result := site.sync(t, app, photo); result.Added != 1 || result.Err != nil {
		t.Fatalf("result = %+v", result)
	}
	if id, _ := app.State.Get("gp_v"); id != "id-gp_v.mp4" {
		t.Fatalf("state = %q", id)
	}
	if left, _ := os.ReadDir(app.spoolDir); len(left) != 0 {
		t.Fatalf("staging files left: %v", left)
	}
}

// The motion video belongs to the photo: when it cannot be stored now, the
// photo is not recorded as imported either.
func TestMotionVideoUploadFailure(t *testing.T) {
	site, server, app := newSite(t)
	site.media["/l=d"] = jpeg
	site.media["/l=dv"] = func(w http.ResponseWriter, r *http.Request) {
		video("l")(w, r)
		io.WriteString(w, "com.apple.quicktime.content.identifier")
	}
	photo := googlephotos.Photo{ID: "l", URL: server.URL + "/l"}
	// 201 without an ID is not a definite rejection. Immich retries are slow,
	// so cancel after the first answer.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	site.upload = func(name string) (int, string) {
		if strings.HasSuffix(name, ".mp4") {
			cancel()
			return 502, `bad gateway`
		}
		return 0, ""
	}
	index := immich.NewAssetIndex()
	scope := accountScope{client: app.Client}
	if _, _, _, _, err := app.processItem(ctx, app.Logger, app.Cfg, scope, "", photo, "Trip", "u", index, nil); err == nil || !strings.Contains(err.Error(), "motion video") {
		t.Fatalf("err = %v, want the motion video failure", err)
	}
	if _, ok := app.State.Get("gp_l"); ok {
		t.Fatal("the still was recorded without its video")
	}
	// A definite rejection does not block the still.
	site.upload = func(name string) (int, string) {
		if strings.HasSuffix(name, ".mp4") {
			return 400, `unsupported`
		}
		return 0, ""
	}
	if id, uploaded, _, _, err := app.processItem(context.Background(), app.Logger, app.Cfg, scope, "", photo, "Trip", "u", index, nil); err != nil || !uploaded || id != "id-gp_l.jpg" {
		t.Fatalf("id = %q uploaded = %v err = %v", id, uploaded, err)
	}
}

func TestRetryMotionVideoGivesUp(t *testing.T) {
	app := &App{}
	for i, want := range []bool{true, true, false, true} {
		if got := app.retryMotionVideo("k"); got != want {
			t.Fatalf("attempt %d: %v, want %v", i+1, got, want)
		}
	}
}

func TestPanicFailsOnlyTheItem(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	app.GPClient = nil // any item that needs a download panics
	_, _, _, _, err := app.processItemSafely(context.Background(), app.Logger, app.Cfg, accountScope{client: app.Client}, "", googlephotos.Photo{ID: "p"}, "", "", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "internal error") {
		t.Fatalf("err = %v", err)
	}
}

// Entries sharing a link with different intervals looked like a changed
// interval on every pass, which synced the album in an endless loop.
func TestScheduleIntervalsAreStable(t *testing.T) {
	albums := []config.GooglePhotosConfig{
		{URL: "https://l/x", SyncInterval: "2h"},
		{URL: "https://l/x", SyncInterval: "6h", ImmichAccountID: "other"},
		{URL: "https://l/y", SyncInterval: "1h"},
	}
	first, second := scheduleIntervals(albums), scheduleIntervals(albums)
	if len(first) != 2 || first["https://l/x"] != second["https://l/x"] {
		t.Fatalf("%v, %v", first, second)
	}
	albums[1].SyncInterval = "3h"
	if scheduleIntervals(albums)["https://l/x"] == first["https://l/x"] {
		t.Fatal("a real change must be noticed")
	}
}

func TestSharedLinkDoesNotSyncInALoop(t *testing.T) {
	site, _, app := newSite(t)
	site.media["/users/me"] = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"id":"u","name":"n"}`) }
	link := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer link.Close()
	app.Cfg.GooglePhotos = []config.GooglePhotosConfig{{URL: link.URL, SyncInterval: "2h"}, {URL: link.URL, SyncInterval: "6h"}}
	var mu sync.Mutex
	runs := 0
	old := scrapeAlbum
	scrapeAlbum = func(context.Context, *googlephotos.Client, string) (*googlephotos.Album, error) {
		mu.Lock()
		defer mu.Unlock()
		runs++
		return &googlephotos.Album{Title: "Trip"}, nil
	}
	defer func() { scrapeAlbum = old }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for app.NextSync().IsZero() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	next := app.NextSync()
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if runs != 2 {
		t.Fatalf("runs = %d, want one per entry", runs)
	}
	if in := time.Until(next); in > 2*time.Hour || in < time.Hour {
		t.Fatalf("next sync in %s, want the shorter interval", in)
	}
}

func TestTruncatedIndexProvesNoDeletion(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	app.State.Set("gp_a", "asset-a")
	index := immich.NewAssetIndex()
	if _, action := app.resolveStateAsset("gp_a", "gp_a", false, index); action != stateSkip {
		t.Fatalf("complete index: action = %v", action)
	}
	index.Truncated = true
	if id, action := app.resolveStateAsset("gp_a", "gp_a", false, index); action != stateUse || id != "asset-a" {
		t.Fatalf("truncated index: action = %v id = %q", action, id)
	}
}

func TestBlockedAlbumIsRecheckedWithOldReport(t *testing.T) {
	app, reject, anna, maria := newPreflightApp(t)
	app.RunPreflight(context.Background())
	due := []config.GooglePhotosConfig{maria}
	nextRun := map[string]time.Time{maria.ScheduleKey(): time.Now(), anna.ScheduleKey(): time.Now().Add(time.Hour)}
	reject.Store(false)

	app.recheckBlockedAlbums(context.Background(), due, nextRun)
	if run, _ := app.skipBlockedAlbums(due, nextRun, time.Now()); len(run) != 0 {
		t.Fatal("a fresh report must be trusted")
	}
	app.preflightReport.FinishedAt = time.Now().Add(-preflightMaxAge)
	app.recheckBlockedAlbums(context.Background(), due, nextRun)
	if run, _ := app.skipBlockedAlbums(due, nextRun, time.Now()); len(run) != 1 {
		t.Fatal("album still blocked by an outdated report")
	}
	if keys := app.takeUnblocked(); len(keys) != 0 {
		t.Fatalf("the due album would sync twice: %v", keys)
	}
}

func TestFailedDescriptionIsRetriedByTheNextSync(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	app.queueDescription(descriptionUpdate{assetID: "a", description: "d"})
	update := <-app.descriptionCh
	app.pending.markFailed(update.record())
	app.enqueueDescriptions(app.pending.takeFailed())
	if got := <-app.descriptionCh; got != update {
		t.Fatalf("requeued %+v", got)
	}
	if again := app.pending.takeFailed(); len(again) != 0 {
		t.Fatalf("queued twice: %v", again)
	}
	// Done in the meantime: nothing to retry.
	app.pending.markFailed(update.record())
	app.pending.done(update.record())
	if again := app.pending.takeFailed(); len(again) != 0 {
		t.Fatalf("finished update retried: %v", again)
	}
}

func TestUnreadablePendingDescriptionsAreNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending")
	if err := os.Mkdir(path, 0755); err != nil { // reading a directory fails
		t.Fatal(err)
	}
	p := &pendingDescriptions{path: path, items: map[string]pendingDescription{}}
	if _, err := p.load(); err == nil {
		t.Fatal("expected a read error")
	}
	p.add(pendingDescription{AssetID: "a", Description: "d"})
	if err := p.save(); err == nil || !strings.Contains(err.Error(), "not saving") {
		t.Fatalf("err = %v", err)
	}
}

// Once an item is in the saved dedup state it is never uploaded again, so its
// description must already be on disk.
func TestDescriptionsAreSavedBeforeDedupState(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	dir := app.Cfg.DataDir
	app.queueDescription(descriptionUpdate{assetID: "a", description: "d"})
	app.State.Set("gp_a", "a")
	if err := (importState{SyncState: app.State, pending: app.pending}).Save(); err != nil {
		t.Fatal(err)
	}
	pending, err1 := os.Stat(filepath.Join(dir, "pending-descriptions.json"))
	state, err2 := os.Stat(filepath.Join(dir, "sync-state.json"))
	if err1 != nil || err2 != nil || pending.ModTime().After(state.ModTime()) {
		t.Fatalf("pending %v (%v), state %v (%v)", pending, err1, state, err2)
	}
}
