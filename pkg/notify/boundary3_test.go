package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
)

// U16: ntfy behind a proxy that redirects http to https. The message became a
// GET of the topic page, which answers 200.
func TestRedirectedNtfyMessageIsAnError(t *testing.T) {
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets++
			io.WriteString(w, "web app")
			return
		}
		http.Redirect(w, r, "/moved", http.StatusMovedPermanently)
	}))
	defer server.Close()
	err := NewNtfyClient().Send(context.Background(), config.NtfyConfig{URL: server.URL, Topic: "t"}, "title", "text", "")
	if err == nil || gets != 0 {
		t.Fatalf("err = %v, GETs = %d: the message was lost and counts as sent", err, gets)
	}
}

func TestLongDescriptionIsCut(t *testing.T) {
	sender := &fakeSender{}
	service := New(sender, enabledConfig(), nil)
	service.SetUserID("u")
	service.Send(context.Background(), EventSyncFailed, "error", "t", strings.Repeat("ü", 9000), nil)
	if n := len(sender.calls[0].Description); n > 4000 {
		t.Fatalf("%d bytes", n)
	}
}
