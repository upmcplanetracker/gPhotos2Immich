package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/privateimport"
)

// libraryAsset is one asset in a fakeLibrary.
type libraryAsset struct {
	ID, Name, Type, SHA1 string
	Zone, Shown          string
	InAlbum, Trashed     bool
}

// fakeLibrary is an Immich server with a few assets and one album, "al".
type fakeLibrary struct {
	t      *testing.T
	mu     sync.Mutex
	assets []*libraryAsset
	calls  []string
	// refuse is the status that answers every asset update when set.
	refuse int
}

func (f *fakeLibrary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	id := strings.TrimPrefix(r.URL.Path, "/assets/")
	switch call := r.Method + " " + r.URL.Path; {
	case call == "GET /server/version":
		io.WriteString(w, `{"major":4,"minor":0,"patch":0}`)
		return
	case call == "GET /albums":
		io.WriteString(w, `[{"id":"al","albumName":"Trip"}]`)
		return
	case call == "GET /albums/al":
		io.WriteString(w, `{"id":"al","albumName":"Trip"}`)
		return
	case call == "POST /search/metadata":
		inAlbum := strings.Contains(string(body), "albumIds")
		var items []map[string]any
		for _, a := range f.assets {
			if inAlbum && a.InAlbum || !inAlbum && strings.HasPrefix(a.Name, "gp_") {
				items = append(items, f.describe(a))
			}
		}
		f.answer(w, map[string]any{"assets": map[string]any{"items": items, "nextCursor": nil}})
		return
	case call == "POST /assets/bulk-upload-check":
		f.calls = append(f.calls, "check")
		var asked struct {
			Assets []struct{ ID, Checksum string }
		}
		json.Unmarshal(body, &asked)
		results := []any{}
		for _, file := range asked.Assets {
			result := map[string]any{"id": file.ID, "action": "accept"}
			for _, a := range f.assets {
				if a.SHA1 != "" && a.SHA1 == file.Checksum {
					result = map[string]any{"id": file.ID, "action": "reject", "reason": "duplicate", "assetId": a.ID, "isTrashed": a.Trashed}
				}
			}
			results = append(results, result)
		}
		f.answer(w, map[string]any{"results": results})
		return
	case call == "PUT /albums/al/assets":
		for _, a := range f.assets {
			if strings.Contains(string(body), a.ID) {
				a.InAlbum = true
				f.calls = append(f.calls, "add "+a.ID)
			}
		}
		io.WriteString(w, `[]`)
		return
	case call == "GET /photo=d":
		f.calls = append(f.calls, "download")
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff\xe0 a photo \xff\xd9"))
		return
	case call == "POST /assets":
		f.calls = append(f.calls, "upload")
		f.assets = append(f.assets, &libraryAsset{ID: "new", Name: "gp_p.jpg", Type: "IMAGE"})
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"new","status":"created"}`)
		return
	case r.Method == http.MethodGet && id != r.URL.Path:
		for _, a := range f.assets {
			if a.ID == id {
				f.calls = append(f.calls, "read "+id)
				f.answer(w, f.describe(a))
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"message":"Not found or no asset.read access"}`)
		return
	case r.Method == http.MethodPatch:
		if f.refuse != 0 {
			f.calls = append(f.calls, "refused "+id)
			w.WriteHeader(f.refuse)
			io.WriteString(w, `{"message":"Missing required permission: asset.update"}`)
			return
		}
		f.calls = append(f.calls, fmt.Sprintf("write %s %s", id, body))
		for _, a := range f.assets {
			if a.ID == id {
				a.Zone = "UTC-5"
			}
		}
		io.WriteString(w, `{}`)
		return
	}
	http.NotFound(w, r)
}

func (f *fakeLibrary) describe(a *libraryAsset) map[string]any {
	return map[string]any{
		"id": a.ID, "originalFileName": a.Name, "type": a.Type, "localDateTime": a.Shown, "hasMetadata": true,
		"exifInfo": map[string]any{"timeZone": a.Zone, "description": "text"},
	}
}

func (f *fakeLibrary) answer(w http.ResponseWriter, value any) {
	if err := json.NewEncoder(w).Encode(value); err != nil {
		f.t.Error(err)
	}
}

// takeCalls returns the calls since the last time, except for listings.
func (f *fakeLibrary) takeCalls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := strings.Join(f.calls, "; ")
	f.calls = nil
	return calls
}

func newLibrary(t *testing.T, assets ...*libraryAsset) (*fakeLibrary, *httptest.Server, *App) {
	t.Helper()
	library := &fakeLibrary{t: t, assets: assets}
	server := httptest.NewServer(library)
	t.Cleanup(server.Close)
	return library, server, newTestApp(t, server.URL)
}

// syncOnce runs one sync cycle of the album "al" as Run does.
func syncOnce(t *testing.T, app *App, photos ...googlephotos.Photo) albumRunResult {
	t.Helper()
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: photos}, nil)
	app.times.reset()
	index, err := app.Client.SearchAssets(context.Background(), "gphotos2immich-go")
	if err != nil {
		t.Fatal(err)
	}
	cycle := newCycle(app, []immich.Album{{Id: "al", AlbumName: "Trip"}}, nil, index)
	result := app.processAlbum(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"}, cycle)
	if result.Err != nil || result.Failed != 0 {
		t.Fatalf("result = %+v", result)
	}
	app.reportTimes()
	return result
}

var (
	eastern = time.FixedZone("", -5*3600)
	evening = time.Date(2026, 12, 24, 20, 0, 5, 0, eastern) // 01:00:05 UTC on the 25th
)

const (
	eveningUTC   = "2026-12-25T01:00:05.000Z"
	eveningLocal = "2026-12-24T20:00:05-05:00"
)

func TestRepairTimesOfEarlierImports(t *testing.T) {
	write := `write v {"dateTimeOriginal":"` + eveningLocal + `"}`
	for name, tt := range map[string]struct {
		zone, shown string
		takenAt     time.Time
		inAlbum     bool
		off         bool
		want        string
	}{
		"in the album":             {"UTC", eveningUTC, evening, true, false, "read v; " + write},
		"in Immich only":           {"", eveningUTC, evening, false, false, "read v; " + write + "; add v"},
		"turned off":               {"UTC", eveningUTC, evening, true, true, ""},
		"right already":            {"UTC-5", "2026-12-24T20:00:05.000Z", evening, true, false, ""},
		"local time without zone":  {"", "2026-12-24T20:00:05.000Z", evening, true, false, ""},
		"date changed by the user": {"UTC", "2026-12-20T12:00:00.000Z", evening, true, false, ""},
		"taken in UTC":             {"UTC", eveningUTC, evening.UTC(), true, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			library, _, app := newLibrary(t, &libraryAsset{ID: "v", Name: "gp_v.mp4", Type: "VIDEO", Zone: tt.zone, Shown: tt.shown, InAlbum: tt.inAlbum})
			app.Cfg.RepairTimes = !tt.off
			video := googlephotos.Photo{ID: "v", IsVideo: true, TakenAt: tt.takenAt}
			syncOnce(t, app, video)
			if calls := library.takeCalls(); calls != tt.want {
				t.Fatalf("calls = %q, want %q", calls, tt.want)
			}
			// Once is enough.
			syncOnce(t, app, video)
			if calls := library.takeCalls(); calls != "" {
				t.Fatalf("second sync: calls = %q", calls)
			}
		})
	}
}

// Listed at the start of the cycle, changed by the user since.
func TestRepairReadsTheAssetAgain(t *testing.T) {
	library, _, app := newLibrary(t, &libraryAsset{ID: "v", Name: "gp_v.mp4", Type: "VIDEO", Zone: "UTC+1", Shown: "2026-12-25T02:00:05.000Z"})
	app.Cfg.RepairTimes = true
	index := immich.NewAssetIndex()
	index.ShownAt["v"] = eveningUTC
	app.repairTime(context.Background(), app.Logger, app.Client, "", "v", evening, nil, index)
	if calls := library.takeCalls(); calls != "read v" {
		t.Fatalf("calls = %q", calls)
	}
}

// The update of a new import is still queued: it brings the right time itself.
func TestRepairLeavesQueuedImportsAlone(t *testing.T) {
	library, _, app := newLibrary(t)
	app.Cfg.RepairTimes = true
	index := immich.NewAssetIndex()
	index.ShownAt["v"] = eveningUTC
	app.queueDescription(descriptionUpdate{assetID: "v", description: "d", takenAt: eveningLocal})
	app.repairTime(context.Background(), app.Logger, app.Client, "", "v", evening, index)
	if calls := library.takeCalls(); calls != "" || len(app.times.seen) != 0 {
		t.Fatalf("calls = %q, seen = %v", calls, app.times.seen)
	}
}

// Without the permission one refusal is enough, not one for each of thousands.
func TestRepairStopsWithoutPermission(t *testing.T) {
	var assets []*libraryAsset
	var photos []googlephotos.Photo
	for i := range 5 {
		id := fmt.Sprintf("v%d", i)
		assets = append(assets, &libraryAsset{ID: id, Name: "gp_" + id + ".mp4", Type: "VIDEO", Zone: "UTC", Shown: eveningUTC, InAlbum: true})
		photos = append(photos, googlephotos.Photo{ID: id, IsVideo: true, TakenAt: evening})
	}
	library, _, app := newLibrary(t, assets...)
	app.Cfg.RepairTimes = true
	library.refuse = http.StatusForbidden
	syncOnce(t, app, photos...)
	if n := strings.Count(library.takeCalls(), "refused"); n != 1 {
		t.Fatalf("%d refused updates, want 1", n)
	}
}

const originalSHA1 = "435be445eef83776ca3aaa9a9d53e8c1d20653d1"

func TestOriginalsInImmichAreReused(t *testing.T) {
	for name, tt := range map[string]struct {
		off, trashed bool
		hash         string
		want         string
	}{
		"original in Immich":    {hash: originalSHA1, want: "check; add own"},
		"turned off":            {off: true, hash: originalSHA1, want: "download; upload; add new"},
		"original in the trash": {trashed: true, hash: originalSHA1, want: "check; download; upload; add new"},
		"another file":          {hash: strings.Repeat("0", 40), want: "check; download; upload; add new"},
		"no hash from Google":   {want: "download; upload; add new"},
	} {
		t.Run(name, func(t *testing.T) {
			library, server, app := newLibrary(t, &libraryAsset{ID: "own", Name: "IMG_1.jpg", Type: "IMAGE", SHA1: originalSHA1, Trashed: tt.trashed})
			app.Cfg.ReuseExistingFiles = !tt.off
			photo := googlephotos.Photo{ID: "p", URL: server.URL + "/photo", TakenAt: evening, FileHash: tt.hash}
			syncOnce(t, app, photo)
			if calls := library.takeCalls(); calls != tt.want {
				t.Fatalf("calls = %q, want %q", calls, tt.want)
			}
			if item, _ := app.State.Get("gp_p"); item == "" {
				t.Fatal("the item was not recorded")
			}
			syncOnce(t, app, photo)
			if calls := library.takeCalls(); calls != "" {
				t.Fatalf("second sync: calls = %q", calls)
			}
		})
	}
}

// An asset with its own file name is not in the index of imported files. With
// dedupMode=repair every sync took it for deleted and downloaded it again.
func TestOwnCopyIsNotDownloadedByEverySync(t *testing.T) {
	library, server, app := newLibrary(t, &libraryAsset{ID: "own", Name: "IMG_1.jpg", Type: "IMAGE", InAlbum: true})
	app.Cfg.DedupMode = config.DedupModeRepair
	app.State.Set("gp_p", "own")
	syncOnce(t, app, googlephotos.Photo{ID: "p", URL: server.URL + "/photo", TakenAt: evening})
	if calls := library.takeCalls(); calls != "" {
		t.Fatalf("calls = %q", calls)
	}
}

type privateItems struct {
	privateimport.WebSource
	items []gphotosweb.MediaItem
}

func (p privateItems) ListAlbumItems(context.Context, string) ([]gphotosweb.MediaItem, error) {
	return p.items, nil
}

// Private albums: an earlier import gets its time, an original in Immich is used.
func TestPrivateAlbumRepairsAndReuses(t *testing.T) {
	library, _, app := newLibrary(t,
		&libraryAsset{ID: "old", Name: "MOV_1.mp4", Type: "VIDEO", Zone: "UTC", Shown: eveningUTC, InAlbum: true},
		&libraryAsset{ID: "own", Name: "IMG_1.jpg", Type: "IMAGE", SHA1: originalSHA1})
	app.Cfg.RepairTimes, app.Cfg.ReuseExistingFiles = true, true
	app.State.Set("gp_private_a", "old")
	previous := webSourceFor
	webSourceFor = func(string) privateimport.WebSource {
		return privateItems{items: []gphotosweb.MediaItem{{Key: "a", TakenAt: evening, IsVideo: true}, {Key: "b", FileHash: originalSHA1}}}
	}
	t.Cleanup(func() { webSourceFor = previous })
	entry := config.GooglePhotosConfig{GoogleAlbumKey: "k", AlbumName: "Trip", ImmichAlbumID: "al"}
	result := app.processPrivateAlbum(context.Background(), entry, newCycle(app, []immich.Album{{Id: "al", AlbumName: "Trip"}}, nil, nil))
	if result.Err != nil || result.Skipped != 2 || result.Added != 0 {
		t.Fatalf("result = %+v", result)
	}
	want := `read old; write old {"dateTimeOriginal":"` + eveningLocal + `"}; add old; check; add own`
	if calls := library.takeCalls(); calls != want {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}
