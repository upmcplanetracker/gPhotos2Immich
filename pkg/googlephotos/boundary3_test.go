package googlephotos

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// U11: a connection that breaks within the first bytes of the video is not
// "this photo has no video"; the still was imported alone for good.
func TestCutOffSidecarIsNotAMissingSidecar(t *testing.T) {
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "5000")
		w.Write([]byte{0, 0, 0, 24, 'f'})
	}))
	_, _, err := DownloadMotionVideoSidecar(context.Background(), client, "https://x/p")
	if err == nil || errors.Is(err, ErrNoSidecar) {
		t.Fatalf("err = %v, want a temporary failure", err)
	}
}

// U12: items that can't be read, or have no ID to remember them by, were
// dropped without a trace unless they were on the first page.
func TestUnreadableItemsAreCounted(t *testing.T) {
	bad, noID := []any{"id"}, []any{nil, []any{"https://x/n", 1, 1}, 1654019272000}
	for name, tt := range map[string]struct {
		page    string
		batches []string
		photos  int
	}{
		"first page": {albumPage([]any{item("a"), bad}, nil), nil, 1},
		"no ID":      {albumPage([]any{item("a"), noID}, nil), nil, 1},
		"later page": {albumPage([]any{item("a")}, "token-1"), []string{batchPage([]any{item("b"), bad}, nil)}, 2},
	} {
		album, err := scrape(t, tt.page, tt.batches...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(album.Photos) != tt.photos || album.Unreadable != 1 {
			t.Errorf("%s: %d photos, %d unreadable", name, len(album.Photos), album.Unreadable)
		}
	}
	if album, err := scrape(t, albumPage([]any{item("a"), item("a")}, nil)); err != nil || album.Unreadable != 0 || len(album.Photos) != 1 {
		t.Errorf("a repeated item is not an unreadable one: %+v %v", album, err)
	}
}
