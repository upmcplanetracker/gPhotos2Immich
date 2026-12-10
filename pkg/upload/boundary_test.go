package upload

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"warreth.dev/gphotos2immich/pkg/gphotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

func bigAlbum(n int) *immich.Album {
	album := &immich.Album{Id: "album-1"}
	for i := 0; i < n; i++ {
		album.Assets = append(album.Assets, immich.AlbumAsset{
			Id: fmt.Sprintf("a%03d", i), OriginalFileName: fmt.Sprintf("IMG_%03d.jpg", i), Type: "IMAGE",
		})
	}
	return album
}

// An interrupted run (timeout or restart) keeps every batch finished before
// it, so the next run continues instead of starting over.
func TestSyncAlbumUploadsInBatchesAndKeepsFinishedBatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upload-state.json")
	state := NewState(path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	google := &fakeGoogle{}
	google.handler = func(req gphotos.UploadRequest) ([]gphotos.UploadResult, error) {
		entries, _ := os.ReadDir(req.StagingDir)
		if len(entries) > uploadBatchSize {
			t.Errorf("batch staged %d files", len(entries))
		}
		results, err := uploadEveryFile(req)
		if google.uploads == 2 {
			cancel() // the container stops during the second batch
		}
		return results, err
	}
	service := &Service{Immich: &fakeImmich{album: bigAlbum(250)}, Google: google, State: state, StagingRoot: t.TempDir()}
	_, err := service.SyncAlbum(ctx, AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "g"})
	if err == nil {
		t.Fatal("expected the cancellation to surface")
	}

	reloaded := NewState(path)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	uploaded, _, _ := reloaded.AlbumSummary("album-1")
	if uploaded != 2*uploadBatchSize {
		t.Fatalf("saved uploads = %d, want both finished batches (%d)", uploaded, 2*uploadBatchSize)
	}

	// The next run only uploads what is left.
	google2 := &fakeGoogle{handler: uploadEveryFile}
	service.Google = google2
	service.State = reloaded
	summary, err := service.SyncAlbum(context.Background(), AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "g"})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Uploaded != 50 || len(google2.files) != 50 {
		t.Fatalf("second run uploaded %d (files %d), want 50", summary.Uploaded, len(google2.files))
	}
}

func TestSyncAlbumNeverUploadsImportedFilesBack(t *testing.T) {
	album := &immich.Album{Id: "album-1", Assets: []immich.AlbumAsset{
		{Id: "a1", OriginalFileName: "gp_AF1Qip123.jpg", Type: "IMAGE"}, // imported, state lost in a crash
		{Id: "a2", OriginalFileName: "IMG_0001.jpg", Type: "IMAGE"},
	}}
	google := &fakeGoogle{handler: uploadEveryFile}
	service := &Service{
		Immich: &fakeImmich{album: album}, Google: google,
		State: NewState(filepath.Join(t.TempDir(), "s.json")), Imported: fakeImported{ids: map[string]bool{}},
		StagingRoot: t.TempDir(),
	}
	if _, err := service.SyncAlbum(context.Background(), AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "g"}); err != nil {
		t.Fatal(err)
	}
	if len(google.files) != 1 || google.files[0] != "a2__IMG_0001.jpg" {
		t.Fatalf("uploaded files = %v", google.files)
	}
}

func TestSyncAlbumIgnoresFilesLeftByKilledRun(t *testing.T) {
	root := t.TempDir()
	leftover := filepath.Join(root, "album-1", "zz__half-written.jpg")
	os.MkdirAll(filepath.Dir(leftover), 0755)
	os.WriteFile(leftover, []byte("trunc"), 0644)

	google := &fakeGoogle{handler: uploadEveryFile}
	service := &Service{
		Immich: &fakeImmich{album: bigAlbum(1)}, Google: google,
		State: NewState(filepath.Join(t.TempDir(), "s.json")), StagingRoot: root,
	}
	if _, err := service.SyncAlbum(context.Background(), AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "g"}); err != nil {
		t.Fatal(err)
	}
	for _, f := range google.files {
		if f == "zz__half-written.jpg" {
			t.Fatal("a file from a killed run was uploaded")
		}
	}
}
