package immich

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// dropConnection closes the connection without a response, the way a proxy
// timeout or a container restart looks to the client.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("hijacking not supported")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestCreateAlbumLostResponseDoesNotCreateDuplicate(t *testing.T) {
	var mu sync.Mutex
	var albums []map[string]any
	creates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/albums":
			creates++
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			albums = append(albums, map[string]any{
				"id":        fmt.Sprintf("album-%d", creates),
				"albumName": body["albumName"],
				"createdAt": time.Now().UTC().Format(time.RFC3339),
			})
			// The album exists now, but the client never hears back.
			dropConnection(t, w)
		case r.Method == http.MethodGet && r.URL.Path == "/albums":
			json.NewEncoder(w).Encode(albums)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	album, err := client.CreateAlbum(context.Background(), "Trip")
	if err != nil {
		t.Fatalf("CreateAlbum = %v", err)
	}
	if album.Id != "album-1" {
		t.Fatalf("album = %+v, want the one the lost request created", album)
	}
	if creates != 1 {
		t.Fatalf("creates = %d, want exactly one", creates)
	}
}

func TestCreateAlbumClientErrorIsNotRetried(t *testing.T) {
	creates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creates++
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
	}))
	defer server.Close()
	if _, err := NewClient(server.URL, "key", 1).CreateAlbum(context.Background(), "Trip"); err == nil {
		t.Fatal("expected an error")
	}
	if creates != 1 {
		t.Fatalf("requests = %d", creates)
	}
}

func TestUploadDuplicateAfterLostResponseIsOurUpload(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if n == 1 {
			// Immich stored the asset, the response was lost.
			dropConnection(t, w)
			return
		}
		w.Write([]byte(`{"id":"asset-1","status":"duplicate"}`))
	}))
	defer server.Close()

	old := uploadRetryDelayForTest(time.Millisecond)
	defer old()

	id, isDup, err := NewClient(server.URL, "key", 1).UploadAsset(context.Background(), []byte("jpeg"), "gp_x.jpg", time.Now(), "desc")
	if err != nil || id != "asset-1" {
		t.Fatalf("id = %q err = %v", id, err)
	}
	if isDup {
		t.Fatal("a duplicate right after a lost response is our own upload; its description must still be written")
	}
}

func TestUploadRealDuplicateStaysDuplicate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte(`{"id":"asset-1","status":"duplicate"}`))
	}))
	defer server.Close()
	_, isDup, err := NewClient(server.URL, "key", 1).UploadAsset(context.Background(), []byte("jpeg"), "gp_x.jpg", time.Now(), "")
	if err != nil || !isDup {
		t.Fatalf("isDup = %v err = %v", isDup, err)
	}
}

func TestLegacySearchStopsWhenServerIgnoresPage(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerVersion(w, r, "3.1.0") {
			return
		}
		requests++
		if requests > 50 {
			t.Error("search loop does not terminate")
			http.Error(w, "stop", http.StatusBadRequest)
			return
		}
		// Old server: ignores "page" and always returns the same full page.
		items := make([]map[string]any, 1000)
		for i := range items {
			items[i] = map[string]any{"id": fmt.Sprintf("a%d", i), "originalFileName": fmt.Sprintf("x%d.jpg", i)}
		}
		json.NewEncoder(w).Encode(map[string]any{"assets": map[string]any{"items": items, "nextPage": "2"}})
	}))
	defer server.Close()

	index, err := NewClient(server.URL, "key", 1).SearchAssets(context.Background(), "dev")
	if err != nil {
		t.Fatal(err)
	}
	if index.Count != 1000 {
		t.Fatalf("count = %d, want each asset once", index.Count)
	}
}

func TestDownloadAssetToFileLeavesNoPartialFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("only part of the file"))
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "asset.jpg")
	if err := NewClient(server.URL, "key", 1).DownloadAssetToFile(context.Background(), "a1", path); err == nil {
		t.Fatal("expected a short-body error")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 0 {
		t.Fatalf("partial files left: %v", entries)
	}
}

// uploadRetryDelayForTest shortens the upload retry delay and returns a
// function that restores it.
func uploadRetryDelayForTest(d time.Duration) func() {
	old := uploadRetryDelay
	uploadRetryDelay = d
	return func() { uploadRetryDelay = old }
}
