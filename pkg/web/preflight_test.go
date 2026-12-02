package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/preflight"
)

func preflightRequest(t *testing.T, s *Server, method string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handlePreflight(w, httptest.NewRequest(method, "/api/preflight", nil))
	var body map[string]any
	if w.Code == http.StatusOK || w.Code == http.StatusConflict {
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %q: %v", w.Body.String(), err)
		}
	}
	return w, body
}

func TestPreflightNotRun(t *testing.T) {
	s := NewServer(filepath.Join(t.TempDir(), "config.json"))
	w, body := preflightRequest(t, s, http.MethodGet)
	if w.Code != http.StatusOK || body["status"] != "not_run" {
		t.Fatalf("GET = %d %v", w.Code, body)
	}
	if w, _ := preflightRequest(t, s, http.MethodDelete); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d", w.Code)
	}
}

func TestPreflightUsesRunningApp(t *testing.T) {
	s := NewServer(filepath.Join(t.TempDir(), "config.json"))
	stored := (&preflight.Runner{Cfg: nil}).Run(context.Background())
	runs := 0
	s.SetPreflight(func(context.Context) *preflight.Report {
		runs++
		return stored
	}, func() *preflight.Report { return stored })

	w, body := preflightRequest(t, s, http.MethodPost)
	if w.Code != http.StatusOK || body["status"] != string(preflight.StatusFail) || runs != 1 {
		t.Fatalf("POST = %d %v runs=%d", w.Code, body, runs)
	}
	if _, body := preflightRequest(t, s, http.MethodGet); body["status"] != string(preflight.StatusFail) {
		t.Fatalf("GET = %v", body)
	}
}

// TestPreflightWithoutAppChecksConfigFile covers a configuration the app
// cannot start with: the button must still run the checks.
func TestPreflightWithoutAppChecksConfigFile(t *testing.T) {
	immichServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/users/me":
			_, _ = w.Write([]byte(`{"id":"u1","name":"Eric"}`))
		case "/api/api-keys/me":
			_, _ = w.Write([]byte(`{"permissions":["all"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer immichServer.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := config.Config{ApiURL: immichServer.URL + "/api", ApiKey: "k", GooglePhotos: []config.GooglePhotosConfig{}}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	s := NewServer(path)
	// A running-app hook that has no app falls back to the file.
	s.SetPreflight(func(context.Context) *preflight.Report { return nil }, func() *preflight.Report { return nil })

	w, body := preflightRequest(t, s, http.MethodPost)
	if w.Code != http.StatusOK || body["status"] != string(preflight.StatusOK) {
		t.Fatalf("POST = %d %v", w.Code, body)
	}
	if _, body := preflightRequest(t, s, http.MethodGet); body["status"] != string(preflight.StatusOK) {
		t.Fatalf("GET after standalone run = %v", body)
	}
}

func TestPreflightRejectsConcurrentRuns(t *testing.T) {
	s := NewServer(filepath.Join(t.TempDir(), "config.json"))
	started := make(chan struct{})
	release := make(chan struct{})
	s.SetPreflight(func(context.Context) *preflight.Report {
		close(started)
		<-release
		return (&preflight.Runner{}).Run(context.Background())
	}, nil)

	done := make(chan int)
	go func() {
		w := httptest.NewRecorder()
		s.handlePreflight(w, httptest.NewRequest(http.MethodPost, "/api/preflight", nil))
		done <- w.Code
	}()
	<-started
	if w, _ := preflightRequest(t, s, http.MethodPost); w.Code != http.StatusConflict {
		t.Fatalf("second POST = %d, want 409", w.Code)
	}
	close(release)
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("first POST = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first POST did not finish")
	}
}
