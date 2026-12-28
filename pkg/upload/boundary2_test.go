package upload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/gphotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

type row = struct{ id, name, typ, live, owner string }

func newBoundaryService(t *testing.T, source *fakeImmich, google *fakeGoogle) *Service {
	t.Helper()
	return &Service{
		Immich: source, Google: google,
		State:       NewState(filepath.Join(t.TempDir(), "upload-state.json")),
		StagingRoot: t.TempDir(),
	}
}

var mapping1 = AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "K"}

// Google gets an asset once, so a Live Photo whose video cannot be fetched
// right now must wait; one whose video no longer exists goes out as a still.
func TestLivePhotoVideoFailure(t *testing.T) {
	for name, tt := range map[string]struct {
		err      error
		uploaded int
	}{
		"transient": {errors.New("connection reset"), 0},
		"gone":      {&immich.HTTPError{StatusCode: 400, Status: "400 Bad Request"}, 1},
		"maintenance": {&immich.HTTPError{StatusCode: 404, Status: "404 Not Found",
			Body: `{"message":"Cannot GET /api/assets/video1/original"}`}, 0},
	} {
		google := &fakeGoogle{handler: uploadEveryFile}
		source := &fakeImmich{
			album:       newAlbum(row{"live1", "IMG_1.HEIC", "IMAGE", "video1", ""}),
			assets:      map[string]*immich.Asset{"video1": {Id: "video1", OriginalFileName: "IMG_1.MOV"}},
			downloads:   livePair,
			downloadErr: map[string]error{"video1": tt.err},
		}
		service := newBoundaryService(t, source, google)
		summary, err := service.SyncAlbum(context.Background(), mapping1)
		if err != nil || summary.Uploaded != tt.uploaded || summary.Failed != 1-tt.uploaded || len(google.files) != tt.uploaded {
			t.Errorf("%s: summary = %+v files = %v err = %v", name, summary, google.files, err)
		}
		// Once Immich answers again, the complete pair is uploaded.
		if tt.uploaded == 0 {
			source.downloadErr = nil
			if _, err := service.SyncAlbum(context.Background(), mapping1); err != nil || len(google.files) != 2 {
				t.Errorf("%s: retry staged %v, err = %v", name, google.files, err)
			}
		}
	}
}

// The still of a waiting pair must not stay in the directory that gotohp
// uploads for the other assets.
func TestWaitingLivePhotoLeavesNoStill(t *testing.T) {
	google := &fakeGoogle{handler: uploadEveryFile}
	service := newBoundaryService(t, &fakeImmich{
		album:       newAlbum(row{"live1", "IMG_1.HEIC", "IMAGE", "video1", ""}, row{"a2", "b.jpg", "IMAGE", "", ""}),
		assets:      map[string]*immich.Asset{"video1": {Id: "video1", OriginalFileName: "IMG_1.MOV"}},
		downloadErr: map[string]error{"video1": errors.New("connection reset")},
	}, google)
	summary, err := service.SyncAlbum(context.Background(), mapping1)
	if err != nil || summary.Uploaded != 1 || summary.Failed != 1 || len(google.files) != 1 || google.files[0] != "a2__b.jpg" {
		t.Fatalf("summary = %+v files = %v err = %v", summary, google.files, err)
	}
}

func TestStagedNamesStayInsideTheStagingDirectory(t *testing.T) {
	google := &fakeGoogle{handler: uploadEveryFile}
	long := strings.Repeat("é", 150) + ".jpg"
	service := newBoundaryService(t, &fakeImmich{album: newAlbum(
		row{"a1", "../../../escape.jpg", "IMAGE", "", ""},
		row{"a2", long, "IMAGE", "", ""},
	)}, google)
	summary, err := service.SyncAlbum(context.Background(), mapping1)
	if err != nil || summary.Uploaded != 2 || summary.Failed != 0 {
		t.Fatalf("summary = %+v err = %v", summary, err)
	}
	if outside, _ := filepath.Glob(filepath.Join(service.StagingRoot, "*.jpg")); len(outside) != 0 {
		t.Fatalf("files outside the staging directory: %v", outside)
	}
	for _, name := range google.files {
		if len(name)+len(".part") > 255 || filepath.Ext(name) != ".jpg" {
			t.Errorf("staged name %q (%d bytes)", name, len(name))
		}
	}
}

func TestSkippedAssetIsNotDownloadedEveryRun(t *testing.T) {
	google := &fakeGoogle{handler: func(req gphotos.UploadRequest) ([]gphotos.UploadResult, error) {
		entries, _ := os.ReadDir(req.StagingDir)
		return []gphotos.UploadResult{{Path: filepath.Join(req.StagingDir, entries[0].Name()), Skipped: true}}, nil
	}}
	service := newBoundaryService(t, &fakeImmich{album: newAlbum(row{"a1", "a.jpg", "IMAGE", "", ""})}, google)
	for range 2 {
		if summary, err := service.SyncAlbum(context.Background(), mapping1); err != nil || summary.Skipped != 1 {
			t.Fatalf("summary = %+v err = %v", summary, err)
		}
	}
	if google.uploads != 1 {
		t.Fatalf("uploads = %d, want 1", google.uploads)
	}
	state, _ := service.State.Get("album-1", "a1")
	state.UploadedAt = time.Now().Add(-skippedRetryInterval)
	service.State.Set("album-1", "a1", state)
	service.SyncAlbum(context.Background(), mapping1)
	if google.uploads != 2 {
		t.Fatalf("uploads = %d, want a retry after a day", google.uploads)
	}
}

// Without a media key nothing can be added to a shared album.
func TestMissingMediaKeyIsNotMarkedAdded(t *testing.T) {
	google := &fakeGoogle{results: []gphotos.UploadResult{{Path: "a1__a.jpg"}}}
	service := newBoundaryService(t, &fakeImmich{album: newAlbum(row{"a1", "a.jpg", "IMAGE", "", ""})}, google)
	service.SharedWriter = &fakeWriter{}
	shared := mapping1
	shared.Shared = true
	summary, err := service.SyncAlbum(context.Background(), shared)
	state, _ := service.State.Get("album-1", "a1")
	if err != nil || summary.Failed != 1 || summary.Uploaded != 0 || state.AddedToAlbum || state.Status != "failed" {
		t.Fatalf("summary = %+v state = %+v err = %v", summary, state, err)
	}
}

type ownerResolver struct{}

func (ownerResolver) ResolveOwner(ownerID string, _ bool) (AccountRoute, bool, bool) {
	if ownerID == "wife" {
		return AccountRoute{GoogleEmail: "wife@example.com"}, true, false
	}
	return AccountRoute{GoogleEmail: "fallback@example.com"}, true, true
}

// When the owner cannot be read, the photo must wait instead of going to the
// fallback account.
func TestUnknownOwnerIsNotSentToTheFallbackAccount(t *testing.T) {
	google := &fakeGoogle{handler: uploadEveryFile}
	source := &fakeImmich{album: newAlbum(row{"a1", "a.jpg", "IMAGE", "", ""})}
	service := newBoundaryService(t, source, google)
	service.Resolver = ownerResolver{}
	summary, err := service.SyncAlbum(context.Background(), mapping1)
	if err != nil || summary.Failed != 1 || google.uploads != 0 {
		t.Fatalf("summary = %+v uploads = %d err = %v", summary, google.uploads, err)
	}
	source.assets = map[string]*immich.Asset{"a1": {Id: "a1", OwnerID: "wife"}}
	if _, err := service.SyncAlbum(context.Background(), mapping1); err != nil || google.req.Account != "wife@example.com" {
		t.Fatalf("account = %q err = %v", google.req.Account, err)
	}
}
