package googlephotos

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckMediaPayload(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0, 0, 0, 0, 0, 0, 0}
	tests := []struct {
		name string
		ct   string
		data []byte
		ok   bool
	}{
		{"jpeg", "image/jpeg", jpeg, true},
		{"jpeg without content type", "", jpeg, true},
		{"unknown binary", "application/octet-stream", []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, true},
		{"empty", "image/jpeg", nil, false},
		{"html page", "text/html; charset=utf-8", []byte("<!doctype html><html>"), false},
		{"html with wrong type", "image/jpeg", []byte("\n  <html><body>Sorry</body></html>"), false},
		{"json error", "application/json", []byte(`{"error":"quota"}`), false},
	}
	for _, tt := range tests {
		err := checkMediaPayload(tt.ct, tt.data)
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}
}

func TestDownloadMediaRejectsInterstitialPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>Before you continue to Google</html>")
	}))
	defer server.Close()
	client := NewClient(slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if _, _, _, _, err := DownloadMedia(context.Background(), client, server.URL+"/photo"); err == nil ||
		!strings.Contains(err.Error(), "instead of media") {
		t.Fatalf("err = %v", err)
	}
}
