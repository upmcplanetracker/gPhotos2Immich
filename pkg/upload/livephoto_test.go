package upload

import (
	"context"
	"path/filepath"
	"testing"

	"warreth.dev/gphotos2immich/pkg/gphotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// Immich keeps a copy of the video inside an Android motion photo. gotohp can't
// join the two, so sending both put the clip into the Google album as well.
func TestMotionPhotoClipIsNotSentSeparately(t *testing.T) {
	google := &fakeGoogle{handler: uploadEveryFile}
	service := newBoundaryService(t, &fakeImmich{
		album:  newAlbum(row{"m1", "PXL_1.MP.jpg", "IMAGE", "clip1", ""}),
		assets: map[string]*immich.Asset{"clip1": {Id: "clip1", OriginalFileName: "PXL_1.MP.mp4"}},
	}, google)
	summary, err := service.SyncAlbum(context.Background(), mapping1)
	if err != nil || summary.Uploaded != 1 || len(google.files) != 1 || google.files[0] != "m1__PXL_1.MP.jpg" {
		t.Fatalf("summary = %+v files = %v err = %v", summary, google.files, err)
	}
}

// If gotohp sends the halves separately after all, the asset is its photo.
func TestResultOfALoneClipIsIgnored(t *testing.T) {
	google := &fakeGoogle{handler: func(req gphotos.UploadRequest) ([]gphotos.UploadResult, error) {
		return []gphotos.UploadResult{
			{Path: filepath.Join(req.StagingDir, "live1__IMG_1.HEIC"), MediaKey: "photo"},
			{Path: filepath.Join(req.StagingDir, "live1__IMG_1.MOV"), MediaKey: "clip"},
		}, nil
	}}
	writer := &fakeWriter{}
	service := newBoundaryService(t, &fakeImmich{
		album:     newAlbum(row{"live1", "IMG_1.HEIC", "IMAGE", "video1", ""}),
		assets:    map[string]*immich.Asset{"video1": {Id: "video1", OriginalFileName: "IMG_1.MOV"}},
		downloads: livePair,
	}, google)
	service.SharedWriter = writer
	mapping := mapping1
	mapping.Shared = true
	summary, err := service.SyncAlbum(context.Background(), mapping)
	if err != nil || summary.Uploaded != 1 || len(writer.calls) != 1 || len(writer.calls[0].keys) != 1 || writer.calls[0].keys[0] != "photo" {
		t.Fatalf("summary = %+v calls = %+v err = %v", summary, writer.calls, err)
	}
	if state, _ := service.State.Get("album-1", "live1"); state.GoogleMediaKey != "photo" {
		t.Fatalf("state = %+v", state)
	}
}
