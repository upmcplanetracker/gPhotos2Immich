package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
)

func TestPreviewEndpoint(t *testing.T) {
	s := NewServer("unused")
	call := func(method, body string) (int, string) {
		w := httptest.NewRecorder()
		s.handlePreview(w, httptest.NewRequest(method, "/api/preview", strings.NewReader(body)))
		return w.Code, w.Body.String()
	}
	link := `{"url":" https://photos.app.goo.gl/x ","immichAccountId":"maria"}`
	if code, _ := call(http.MethodPost, link); code != http.StatusServiceUnavailable {
		t.Fatalf("without an app: %d", code)
	}

	var got config.GooglePhotosConfig
	ready, failure := true, error(nil)
	s.SetPreview(func(_ context.Context, album config.GooglePhotosConfig) (any, bool, error) {
		got = album
		if code, _ := call(http.MethodPost, link); code != http.StatusConflict {
			t.Errorf("two previews at once: %d", code)
		}
		return map[string]int{"items": 3}, ready, failure
	})
	if code, body := call(http.MethodPost, link); code != http.StatusOK || !strings.Contains(body, `"items":3`) {
		t.Fatalf("%d %s", code, body)
	}
	if got.URL != "https://photos.app.goo.gl/x" || got.ImmichAccountID != "maria" {
		t.Fatalf("album = %+v", got)
	}
	ready = false
	if code, _ := call(http.MethodPost, link); code != http.StatusServiceUnavailable {
		t.Fatalf("app not running: %d", code)
	}
	ready, failure = true, errors.New("failed to fetch album: 404")
	if code, body := call(http.MethodPost, link); code != http.StatusBadGateway || !strings.Contains(body, "404") {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := call(http.MethodGet, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", code)
	}
	for _, body := range []string{"", "nonsense", "{}", `{"albumName":"Trip"}`} {
		if code, _ := call(http.MethodPost, body); code != http.StatusBadRequest {
			t.Fatalf("%q: %d", body, code)
		}
	}
}
