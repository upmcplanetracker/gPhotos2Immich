package immich

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// U16: net/http repeats a redirected POST or PUT as a GET without its body. The
// GET works, so a description or live-photo link counted as written.
func TestRedirectedWriteIsAnError(t *testing.T) {
	var gets atomic.Int32
	client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if answerVersion(w, r, "4.0.1") {
			return
		}
		if r.Method == http.MethodGet {
			gets.Add(1)
			io.WriteString(w, `{"id":"a"}`)
			return
		}
		http.Redirect(w, r, "/moved", http.StatusMovedPermanently)
	})
	started := time.Now()
	err := client.UpdateAssetDescription(context.Background(), "a", "text")
	if err == nil || gets.Load() != 0 || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("err = %v, GETs = %d", err, gets.Load())
	}
	if _, _, err := client.UploadAsset(context.Background(), []byte("x"), "gp_a.jpg", time.Now(), ""); err == nil {
		t.Error("a redirected upload must fail")
	}
	if time.Since(started) > time.Second {
		t.Error("a redirect was retried")
	}
}

// 308 (Caddy's http to https) keeps method and body, so it still works.
func TestRedirectThatKeepsTheMethodIsFollowed(t *testing.T) {
	var body string
	client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/moved" {
			http.Redirect(w, r, "/moved", http.StatusPermanentRedirect)
			return
		}
		if r.Method == http.MethodGet {
			return // the version is unknown
		}
		data, _ := io.ReadAll(r.Body)
		body = r.Method + string(data)
		io.WriteString(w, `{}`)
	})
	if err := client.UpdateAssetDescription(context.Background(), "a", "text"); err != nil || body != `PATCH{"description":"text"}` {
		t.Fatalf("err = %v, body = %q", err, body)
	}
}

// net/http drops Authorization on a redirect to another host, but not x-api-key.
func TestAPIKeyIsNotSentToAnotherHost(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			leaked.Store(true)
		}
		io.WriteString(w, `{"id":"u","name":"n"}`)
	}))
	defer other.Close()
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	client := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target, http.StatusFound) })
	_, _, err := client.GetUserOnce(context.Background())
	if leaked.Load() || err == nil {
		t.Fatalf("key leaked = %v, err = %v", leaked.Load(), err)
	}
}

func TestErrorTextIsBounded(t *testing.T) {
	err := &HTTPError{StatusCode: 502, Status: "502 Bad Gateway", Body: strings.Repeat("<html>", 5000)}
	if n := len(err.Error()); n > 700 {
		t.Fatalf("error text has %d bytes", n)
	}
}
