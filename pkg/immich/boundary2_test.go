package immich

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/stall"
)

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	return NewClient(server.URL, "key", 1)
}

// Immich answers 200 even when it refuses single assets.
func TestAddAssetsToAlbumReportsRefusedAssets(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"id":"a","success":true},{"id":"b","success":false,"error":"duplicate"},{"id":"c","success":false,"error":"no_permission"}]`)
	})
	err := c.AddAssetsToAlbum(context.Background(), "album", []string{"a", "b", "c"})
	var refused *AlbumAddError
	if !errors.As(err, &refused) || len(refused.Failed) != 1 || refused.Failed["c"] != "no_permission" {
		t.Fatalf("err = %v", err)
	}
}

func TestRejectedUploadIsSentOnce(t *testing.T) {
	defer uploadRetryDelayForTest(time.Millisecond)()
	for status, want := range map[int]int{http.StatusUnauthorized: 1, http.StatusRequestEntityTooLarge: 1, http.StatusTooManyRequests: 4, http.StatusBadGateway: 4} {
		sent := 0
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			sent++
			w.WriteHeader(status)
		})
		_, _, err := c.UploadAsset(context.Background(), []byte("x"), "gp_x.jpg", time.Now(), "")
		if err == nil || sent != want {
			t.Errorf("status %d: sent %d times, want %d (err %v)", status, sent, want, err)
		}
	}
}

func TestUploadWithoutIDIsAnError(t *testing.T) {
	defer uploadRetryDelayForTest(time.Millisecond)()
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"id":"","status":"created"}`)
	})
	if id, _, err := c.UploadAsset(context.Background(), []byte("x"), "gp_x.jpg", time.Now(), ""); err == nil {
		t.Fatalf("id = %q, want an error", id)
	}
}

// A server that stops reading must not hang the upload; one that is slow but
// reading is fine.
func TestUploadStallsOut(t *testing.T) {
	old := transferIdle
	transferIdle = 150 * time.Millisecond
	defer func() { transferIdle = old }()
	defer uploadRetryDelayForTest(time.Millisecond)()
	release := make(chan struct{})
	c := serve(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer close(release)
	done := make(chan error, 1)
	go func() {
		_, _, err := c.UploadAsset(context.Background(), make([]byte, 64<<20), "gp_x.mp4", time.Now(), "")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, stall.ErrStalled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("upload hangs")
	}
}

func TestDownloadStallsOut(t *testing.T) {
	old := transferIdle
	transferIdle = 100 * time.Millisecond
	defer func() { transferIdle = old }()
	release := make(chan struct{})
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		io.WriteString(w, "part")
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)
	if err := c.DownloadAssetToFile(context.Background(), "a", t.TempDir()+"/x"); !errors.Is(err, stall.ErrStalled) {
		t.Fatalf("err = %v", err)
	}
}

// One asset with an unusable date must not hide the rest of the library.
func TestBadAssetDateDoesNotFailTheListing(t *testing.T) {
	body := `{"assets":{"items":[
		{"id":"1","originalFileName":"gp_1.jpg","type":"IMAGE","fileCreatedAt":"+020240-01-01T00:00:00.000Z"},
		{"id":"2","originalFileName":"gp_2.jpg","type":"IMAGE","fileCreatedAt":"2024-05-01T12:00:00.000Z","ownerId":"u"}],"nextPage":null}}`
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"id":"al","assets":[]}`)
			return
		}
		io.WriteString(w, body)
	})
	if index, err := c.SearchAssets(context.Background(), "d"); err != nil || index.Count != 2 {
		t.Fatalf("index = %+v err = %v", index, err)
	}
	album, err := c.GetAlbum(context.Background(), "al")
	if err != nil || len(album.Assets) != 2 || !album.Assets[0].FileCreatedAt.IsZero() || album.Assets[1].FileCreatedAt.Year() != 2024 {
		t.Fatalf("album = %+v err = %v", album, err)
	}
	var asset AlbumAsset
	if err := json.Unmarshal([]byte(`{"id":"3","ownerId":"u","fileCreatedAt":"-000001-01-01T00:00:00Z"}`), &asset); err != nil || asset.OwnerID != "u" {
		t.Fatalf("asset = %+v err = %v", asset, err)
	}
}

func TestIndexIsMarkedTruncatedWhenPaginationStalls(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"assets":{"items":[{"id":"1","originalFileName":"gp_1.jpg"}],"nextCursor":"same"}}`)
	})
	index, err := c.SearchAssets(context.Background(), "d")
	if err != nil || index.Count != 1 || !index.Truncated {
		t.Fatalf("index = %+v err = %v", index, err)
	}
	album, err := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"id":"al"}`)
			return
		}
		io.WriteString(w, `{"assets":{"items":[{"id":"1"}],"nextPage":"2"}}`)
	}).GetAlbum(context.Background(), "al")
	if err != nil || !album.Truncated {
		t.Fatalf("album = %+v err = %v", album, err)
	}
}

func TestUnusableAnswersAreErrors(t *testing.T) {
	for _, body := range []string{`null`, `{}`, `<html>`} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
		if albums, err := c.GetAlbums(context.Background()); err == nil {
			t.Errorf("GetAlbums(%s) = %v, want an error", body, albums)
		}
		if id, _, err := c.GetUser(context.Background()); err == nil {
			t.Errorf("GetUser(%s) = %q, want an error", body, id)
		}
	}
}
