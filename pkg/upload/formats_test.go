package upload

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/gphotos"
)

// Files of a type gotohp leaves out without a word were downloaded and counted
// as failed on every run.
func TestFilesGoogleDoesNotTakeAreLeftOut(t *testing.T) {
	var sent []string
	google := &fakeGoogle{handler: func(req gphotos.UploadRequest) ([]gphotos.UploadResult, error) {
		results, err := uploadEveryFile(req)
		for _, result := range results {
			_, name, _ := strings.Cut(filepath.Base(result.Path), "__")
			sent = append(sent, name)
		}
		return results, err
	}}
	service := newBoundaryService(t, &fakeImmich{album: newAlbum(
		asset{"a", "a.JXL", "IMAGE", "", ""},
		asset{"b", "b.psd", "IMAGE", "", ""},
		asset{"c", "c.HEIC", "IMAGE", "", ""},
		asset{"d", "d.jfif", "IMAGE", "", ""},
		asset{"e", "", "IMAGE", "", ""},
	)}, google)
	mapping := AlbumMapping{ImmichAlbumID: "album-1", GoogleAlbumKey: "K"}
	for range 2 {
		summary, err := service.SyncAlbum(context.Background(), mapping)
		if err != nil || summary.Failed != 0 {
			t.Fatalf("summary = %+v, err = %v", summary, err)
		}
	}
	slices.Sort(sent)
	if got := strings.Join(sent, " "); got != "c.HEIC d.jpg e.jpg" {
		t.Fatalf("sent %q", got)
	}
	state, _ := service.State.Get("album-1", "a")
	if state.Status != "skipped" || !strings.Contains(state.Error, ".jxl") {
		t.Fatalf("state = %+v, want skipped with the reason", state)
	}
}
