package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			if _, err := io.ReadAll(r.Body); err != nil {
				http.Error(w, "too large", http.StatusRequestEntityTooLarge)
				return
			}
		}
		w.Write([]byte("handled"))
	})
}

func TestHardenAuth(t *testing.T) {
	h := harden(okHandler(), Security{User: "admin", Password: "s3cret"})

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("no credentials: %d %v", w.Code, w.Header())
	}

	for _, creds := range [][2]string{{"admin", "wrong"}, {"root", "s3cret"}} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.SetBasicAuth(creds[0], creds[1])
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%v accepted", creds)
		}
	}

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.SetBasicAuth("admin", "s3cret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "handled" {
		t.Fatalf("valid credentials: %d %s", w.Code, w.Body.String())
	}

	// The health check never needs credentials.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, HealthPath, nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "ok" {
		t.Fatalf("healthz: %d %s", w.Code, w.Body.String())
	}
}

func TestHardenWithoutPasswordKeepsOpenAccess(t *testing.T) {
	h := harden(okHandler(), Security{})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
	} {
		if got := w.Header().Get(header); got != want {
			t.Fatalf("%s = %q", header, got)
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q", w.Header().Get("Content-Security-Policy"))
	}
}

func TestHardenSameOriginCheck(t *testing.T) {
	h := harden(okHandler(), Security{})
	cases := []struct {
		name   string
		method string
		header map[string]string
		want   int
	}{
		{"same origin", http.MethodPost, map[string]string{"Origin": "http://example.com"}, http.StatusOK},
		{"cross origin", http.MethodPost, map[string]string{"Origin": "http://evil.test"}, http.StatusForbidden},
		{"fetch metadata cross-site", http.MethodPost, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"null origin", http.MethodPost, map[string]string{"Origin": "null"}, http.StatusForbidden},
		{"script without browser headers", http.MethodPost, nil, http.StatusOK},
		{"cross-site GET is allowed", http.MethodGet, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "http://example.com/api/config", strings.NewReader("{}"))
			for k, v := range tc.header {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
		})
	}
}

func TestHardenBodyLimit(t *testing.T) {
	h := harden(okHandler(), Security{})
	big := strings.NewReader(strings.Repeat("x", maxRequestBody+1))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/config", big))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", w.Code)
	}
}

func TestSecurityFromEnv(t *testing.T) {
	t.Setenv("WEBUI_USER", "")
	t.Setenv("WEBUI_PASSWORD", "env-pass")
	t.Setenv("WEBUI_PASSWORD_FILE", "")
	sec, err := SecurityFromEnv()
	if err != nil || sec.User != "admin" || sec.Password != "env-pass" || !sec.AuthEnabled() {
		t.Fatalf("sec=%+v err=%v", sec, err)
	}

	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte("file-pass\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBUI_PASSWORD_FILE", file)
	t.Setenv("WEBUI_USER", "eric")
	sec, err = SecurityFromEnv()
	if err != nil || sec.User != "eric" || sec.Password != "file-pass" {
		t.Fatalf("file: sec=%+v err=%v", sec, err)
	}

	t.Setenv("WEBUI_PASSWORD_FILE", filepath.Join(t.TempDir(), "missing"))
	if _, err := SecurityFromEnv(); err == nil {
		t.Fatal("missing password file must be an error")
	}
}

func TestListenAddr(t *testing.T) {
	cases := map[string]string{
		"":           ":8080",
		"127.0.0.1":  "127.0.0.1:8080",
		"::1":        "[::1]:8080",
		"[::1]":      "[::1]:8080",
		" 10.0.0.5 ": "10.0.0.5:8080",
	}
	for in, want := range cases {
		if got := ListenAddr(in, 8080); got != want {
			t.Fatalf("ListenAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

// GET /api/sync exists for Home Assistant. It starts a sync, so a page on
// another site must not be able to call it.
func TestSyncIsNotStartedByAnotherSite(t *testing.T) {
	for site, want := range map[string]int{"": http.StatusOK, "none": http.StatusOK, "same-origin": http.StatusOK, "cross-site": http.StatusForbidden} {
		started := make(chan struct{}, 1)
		server := NewServer("unused")
		server.OnSyncTrigger = func() { started <- struct{}{} }
		r := httptest.NewRequest(http.MethodGet, "http://example.com/sync_now", nil)
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		server.handleSync(w, r)
		if w.Code != want {
			t.Errorf("site %q: status %d, want %d", site, w.Code, want)
		}
	}
}
