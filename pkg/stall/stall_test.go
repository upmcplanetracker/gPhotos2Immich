package stall

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func get(t *testing.T, url string, idle time.Duration) (*http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := NewWatchdog(cancel, idle)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		return nil, w.Err(err)
	}
	resp.Body = Body(resp.Body, w)
	return resp, nil
}

// A connection that stays open but goes silent mid-body must fail instead of
// blocking its reader forever.
func TestBodyStallsOut(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	resp, err := get(t, server.URL, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, ErrStalled) {
		t.Fatalf("err = %v, want ErrStalled", err)
	}
}

// Slow but steady transfers may take far longer than the idle limit, and a
// consumer that pauses between reads is not a stall.
func TestBodyAllowsSlowTransfersAndSlowConsumers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 8; i++ {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer server.Close()
	resp, err := get(t, server.URL, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(300 * time.Millisecond)
	if data, err := io.ReadAll(resp.Body); err != nil || string(data) != "xxxxxxxx" {
		t.Fatalf("data = %q err = %v", data, err)
	}
}

func TestSourceStopsAtEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := NewWatchdog(cancel, 50*time.Millisecond)
	if _, err := io.ReadAll(Source(strings.NewReader("abc"), w)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("the watchdog must not fire while waiting for the response")
	}
}
