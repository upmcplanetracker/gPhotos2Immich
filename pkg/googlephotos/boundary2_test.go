package googlephotos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/stall"
)

func shortenBackoff(t *testing.T) {
	t.Helper()
	old := baseBackoff
	baseBackoff = time.Millisecond
	t.Cleanup(func() { baseBackoff = old })
}

func item(id string) []any { return []any{id, []any{"https://x/" + id, 1, 1}, 1654019272000} }

func albumPage(items any, token any) string {
	data, _ := json.Marshal([]any{nil, items, token, []any{"KEY"}})
	return `<meta property="og:title" content="Trip"><script>AF_initDataCallback({key: 'ds:1', hash: '1', data:` + string(data) + `});</script>`
}

func batchPage(items any, token any) string {
	payload, _ := json.Marshal([]any{nil, items, token})
	line, _ := json.Marshal([]any{[]any{"wrb.fr", "snAcKc", string(payload), nil, nil, nil, "generic"}})
	return ")]}'\n\n1\n" + string(line) + "\n"
}

func scrape(t *testing.T, page string, batches ...string) (*Album, error) {
	t.Helper()
	calls := 0
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			io.WriteString(w, batches[min(calls, len(batches)-1)])
			calls++
			if calls > 10 {
				t.Fatal("pagination does not stop")
			}
			return
		}
		io.WriteString(w, page)
	}))
	return ScrapeAlbum(context.Background(), client, "https://photos.google.com/share/KEY")
}

func TestScrapeAlbumPagination(t *testing.T) {
	first := albumPage([]any{item("a")}, "token-one")
	tests := []struct {
		name       string
		batches    []string
		photos     int
		incomplete bool
	}{
		{"last page has items", []string{batchPage([]any{item("b")}, nil)}, 2, false},
		// The end of the album, not a failure on every sync.
		{"last page is empty", []string{batchPage(nil, nil)}, 1, false},
		{"token repeats", []string{batchPage([]any{item("b")}, "token-one")}, 1, true},
		{"empty page with more to come", []string{batchPage([]any{}, "token-two")}, 1, true},
		{"unknown item format", []string{batchPage([]any{"x"}, nil)}, 1, true},
		{"unknown list format", []string{batchPage("x", nil)}, 1, true},
	}
	for _, tt := range tests {
		album, err := scrape(t, first, tt.batches...)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if len(album.Photos) != tt.photos || (album.Incomplete != nil) != tt.incomplete {
			t.Errorf("%s: photos = %d incomplete = %v", tt.name, len(album.Photos), album.Incomplete)
		}
	}
}

// A changed page format must be an error, not an empty album.
func TestScrapeAlbumRejectsUnknownFormat(t *testing.T) {
	for name, items := range map[string]any{"items": []any{"x", "y"}, "list": "x"} {
		if album, err := scrape(t, albumPage(items, nil)); err == nil {
			t.Errorf("%s: album = %+v, want an error", name, album)
		}
	}
	if album, err := scrape(t, albumPage(nil, nil)); err != nil || len(album.Photos) != 0 {
		t.Errorf("empty album: %+v, %v", album, err)
	}
}

func TestExtractTimestampKeepsOldDates(t *testing.T) {
	uploaded := 1784785332472.0
	for _, want := range []time.Time{
		time.Date(1985, 7, 4, 12, 0, 0, 0, time.UTC),
		time.Date(1969, 7, 20, 20, 17, 0, 0, time.UTC),
		time.Date(1901, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		got := extractTimestamp([]any{"id", []any{}, float64(want.UnixMilli()), "x", 0.0, uploaded})
		if !got.Equal(want) {
			t.Errorf("got %v, want %v", got.UTC(), want)
		}
	}
	// Seconds are still recognized, and other small numbers are not dates.
	if got := extractTimestamp([]any{"id", []any{}, 1654019272.0}); got.Unix() != 1654019272 {
		t.Errorf("seconds: %v", got)
	}
	if got := extractTimestamp([]any{"id", []any{}, nil, "x", 14400000.0}); !got.IsZero() {
		t.Errorf("offset taken for a date: %v", got)
	}
}

func TestMotionVideoFailureIsReported(t *testing.T) {
	shortenBackoff(t)
	for status, transient := range map[int]bool{http.StatusNotFound: false, http.StatusForbidden: false, http.StatusBadGateway: true, http.StatusTooManyRequests: true} {
		client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "=dv") {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(fakeJPEG())
		}))
		media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item"}, "")
		if err != nil || media.Kind != "image" || (media.SidecarErr != nil) != transient {
			t.Errorf("status %d: media = %+v err = %v", status, media, err)
		}
	}
}

func TestLivePhotoVideoIsDownloadedOnce(t *testing.T) {
	videos := 0
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "=dv") {
			videos++
			w.Header().Set("Content-Type", "video/quicktime")
			w.Write(append(videoPayload("qt  "), "com.apple.quicktime.content.identifier"...))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(fakeJPEG())
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item"}, "")
	if err != nil || media.Kind != "live" || videos != 1 {
		t.Fatalf("kind = %q videos = %d err = %v", media.Kind, videos, err)
	}
}

func TestVideoIsStreamedToDisk(t *testing.T) {
	dir := t.TempDir()
	payload := videoPayload("isom")
	mode := "ok"
	var paths []string
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch mode {
		case "html":
			w.Header().Set("Content-Type", "video/mp4")
			io.WriteString(w, "<html>sorry</html>")
		default:
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(payload)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item", IsVideo: true}, dir)
	if err != nil || media.Kind != "video" || media.Ext != ".mp4" || media.Data != nil || media.Size != int64(len(payload)) {
		t.Fatalf("media = %+v err = %v", media, err)
	}
	if data, _ := os.ReadFile(media.Path); string(data) != string(payload) {
		t.Fatal("file differs from the stream")
	}
	if len(paths) != 1 {
		t.Fatalf("requests = %v, want only the stream", paths)
	}
	os.Remove(media.Path)
	mode = "html"
	if media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item", IsVideo: true}, dir); err == nil {
		t.Fatalf("media = %+v, want an error for a web page", media)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

func TestTruncatedVideoLeavesNoFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", "100000")
		w.Write(videoPayload("isom"))
	}))
	defer server.Close()
	dir := t.TempDir()
	if _, err := DownloadItemMedia(context.Background(), integrationClient(), Photo{URL: server.URL + "/item", IsVideo: true}, dir); err == nil {
		t.Fatal("expected an error")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

func TestClientStopsOnSilenceRedirectLoopAndLongRetryAfter(t *testing.T) {
	shortenBackoff(t)
	old := transferIdle
	transferIdle = 100 * time.Millisecond
	defer func() { transferIdle = old }()
	release := make(chan struct{})
	limited := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/silent":
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-release
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/limited":
			limited++
			w.Header().Set("Retry-After", "86400")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer server.Close()
	defer close(release)
	client := integrationClient()
	resp, err := client.Get(context.Background(), server.URL+"/silent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, stall.ErrStalled) {
		t.Fatalf("silent: %v", err)
	}
	resp.Body.Close()
	for _, path := range []string{"/loop", "/limited"} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if _, err := client.Get(ctx, server.URL+path); err == nil || ctx.Err() != nil {
			t.Errorf("%s: err = %v ctx = %v", path, err, ctx.Err())
		}
		cancel()
	}
	if limited != 1 {
		t.Errorf("rate-limited requests = %d, want 1", limited)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	for value, want := range map[string]string{"30": "30s", now.Add(time.Minute).Format(http.TimeFormat): "1m0s", now.Add(-time.Minute).Format(http.TimeFormat): "0s", "": "", "soon": "", "-5": ""} {
		got := ""
		if d, ok := retryAfter(value, now); ok {
			got = fmt.Sprint(d)
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", value, got, want)
		}
	}
}
