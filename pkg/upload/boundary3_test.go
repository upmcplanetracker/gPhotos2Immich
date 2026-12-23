package upload

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/gphotos"
)

type asset = struct{ id, name, typ, live, owner string }

// refusal is an error of the album add that a retry cannot change.
type refusal struct{}

func (refusal) Error() string { return "refused" }
func (refusal) Refused() bool { return true }

// pickyWriter refuses every call that holds one of the bad keys.
type pickyWriter struct {
	bad   map[string]bool
	added []string
	calls int
}

func (*pickyWriter) Available() bool { return true }
func (p *pickyWriter) AddItems(_ context.Context, _ string, _ bool, keys []string) error {
	p.calls++
	for _, key := range keys {
		if p.bad[key] || p.bad["*"] {
			return refusal{}
		}
	}
	p.added = append(p.added, keys...)
	return nil
}

func pendingService(t *testing.T, writer SharedAlbumWriter, age time.Duration, pending ...string) (*Service, *fakeGoogle) {
	t.Helper()
	assets := []asset{{"new", "new.jpg", "IMAGE", "", ""}}
	for _, id := range pending {
		assets = append(assets, asset{id, id + ".jpg", "IMAGE", "", ""})
	}
	google := &fakeGoogle{handler: uploadEveryFile}
	service := newBoundaryService(t, &fakeImmich{album: newAlbum(assets...)}, google)
	service.SharedWriter = writer
	for _, id := range pending {
		service.State.Set("album-1", id, AssetState{GoogleMediaKey: "g-" + id, Status: "uploaded", UploadedAt: time.Now().Add(-age)})
	}
	return service, google
}

// U4: a photo deleted in Google between its upload and the album add made
// every later run of the album stop at the same place.
func TestOneRefusedItemDoesNotBlockTheAlbum(t *testing.T) {
	writer := &pickyWriter{bad: map[string]bool{"g-gone": true}}
	service, _ := pendingService(t, writer, time.Minute, "a", "gone", "b")
	mapping := AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "K", Shared: true}
	if _, err := service.SyncAlbum(context.Background(), mapping); err != nil {
		t.Fatal(err)
	}
	slices.Sort(writer.added)
	if got := strings.Join(writer.added, " "); got != "g-a g-b g-new" {
		t.Fatalf("added %q", got)
	}
	state, _ := service.State.Get("album-1", "gone")
	if state.Status != "skipped" || state.Error == "" {
		t.Fatalf("state = %+v, want set aside for a day", state)
	}
}

// The album itself is refused: nothing new is uploaded, no item is given up on
// and Google isn't asked once per photo.
func TestRefusedAlbumStopsTheRun(t *testing.T) {
	ids := strings.Split("a b c d e f g h i j k l", " ")
	writer := &pickyWriter{bad: map[string]bool{"*": true}}
	service, google := pendingService(t, writer, time.Minute, ids...)
	mapping := AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "K", Shared: true}
	if _, err := service.SyncAlbum(context.Background(), mapping); err == nil {
		t.Fatal("expected an error")
	}
	if google.uploads != 0 || writer.calls > 6 || len(service.State.PendingAlbumAdds("album-1")) != len(ids) {
		t.Fatalf("uploads = %d, calls = %d, pending = %d", google.uploads, writer.calls, len(service.State.PendingAlbumAdds("album-1")))
	}
}

// A single refused item looks like a refused album; after a day it is set aside.
func TestOldRefusedItemIsSetAside(t *testing.T) {
	writer := &pickyWriter{bad: map[string]bool{"g-gone": true}}
	service, _ := pendingService(t, writer, 25*time.Hour, "gone")
	mapping := AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "K", Shared: true}
	if _, err := service.SyncAlbum(context.Background(), mapping); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(writer.added, "g-new") {
		t.Fatalf("added = %v", writer.added)
	}
}

// U3: everything counted as uploaded, so a newly linked Google album stayed empty.
func TestNewTargetAlbumGetsThePhotos(t *testing.T) {
	for _, shared := range []bool{false, true} {
		google := &fakeGoogle{handler: uploadEveryFile}
		writer := &fakeWriter{}
		service := newBoundaryService(t, &fakeImmich{album: newAlbum(asset{"a", "a.jpg", "IMAGE", "", ""})}, google)
		service.SharedWriter = writer
		sync := func(key, url string) Summary {
			t.Helper()
			summary, err := service.SyncAlbum(context.Background(), AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: key, GoogleAlbumURL: url, Shared: shared})
			if err != nil {
				t.Fatal(err)
			}
			return summary
		}
		sync("OLD", "https://l/old")
		// The same link read with another key is not a new album.
		if again := sync("FLAP", "https://l/old"); again.Uploaded != 0 {
			t.Errorf("shared=%v: uploaded again: %+v", shared, again)
		}
		writer.calls = nil
		moved := sync("NEW", "https://l/new")
		if moved.Uploaded != 1 {
			t.Errorf("shared=%v: summary = %+v, want the photo in the new album", shared, moved)
		}
		if shared {
			if len(writer.calls) != 1 || writer.calls[0].albumKey != "NEW" || google.uploads != 1 {
				t.Errorf("calls = %+v, uploads = %d: an add is enough", writer.calls, google.uploads)
			}
		} else if google.req.AlbumKey != "NEW" {
			t.Errorf("uploaded to %q", google.req.AlbumKey)
		}
		if again := sync("NEW", "https://l/new"); again.Uploaded != 0 {
			t.Errorf("shared=%v: repeated: %+v", shared, again)
		}
	}
}

func TestRetargetSurvivesReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	state := NewState(path)
	state.Set("al", "a", AssetState{GoogleMediaKey: "g", Status: "uploaded", AddedToAlbum: true})
	state.SetAlbumMeta("al", "OLD", "https://l/old", time.Now())
	google := &fakeGoogle{results: []gphotos.UploadResult{}}
	service := newBoundaryService(t, &fakeImmich{album: newAlbum()}, google)
	service.State = state
	service.SharedWriter = &fakeWriter{err: context.DeadlineExceeded}
	_, _ = service.SyncAlbum(context.Background(), AlbumMapping{ImmichAlbumID: "al", GoogleAlbumKey: "NEW", GoogleAlbumURL: "https://l/new", Shared: true})
	reloaded := NewState(path)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.PendingAlbumAdds("al")) != 1 {
		t.Fatal("an interrupted run forgot that the album changed")
	}
}
