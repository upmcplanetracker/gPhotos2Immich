package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// maxRequestBody caps request bodies. The largest legitimate body is a pasted
// cookies.txt, which is a few kilobytes.
const maxRequestBody = 4 << 20

// HealthPath answers without authentication so container health checks work
// when the Web UI password is set. It reveals nothing but "ok".
const HealthPath = "/healthz"

// contentSecurityPolicy fits the single-file UI: inline script and style,
// same-origin API calls and the live event stream, and Google album covers.
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; connect-src 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'"

// Security configures the Web UI hardening. The zero value keeps the original
// behavior except for the always-on headers, body limit and origin check.
type Security struct {
	// User and Password enable HTTP Basic authentication when Password is set.
	User     string
	Password string
}

// SecurityFromEnv reads WEBUI_USER (default "admin"), WEBUI_PASSWORD and
// WEBUI_PASSWORD_FILE. The file wins so the password can come from a Podman or
// Docker secret instead of the environment.
func SecurityFromEnv() (Security, error) {
	sec := Security{
		User:     strings.TrimSpace(os.Getenv("WEBUI_USER")),
		Password: os.Getenv("WEBUI_PASSWORD"),
	}
	if sec.User == "" {
		sec.User = "admin"
	}
	if path := strings.TrimSpace(os.Getenv("WEBUI_PASSWORD_FILE")); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return sec, fmt.Errorf("read WEBUI_PASSWORD_FILE: %w", err)
		}
		sec.Password = strings.TrimRight(string(data), "\r\n")
	}
	return sec, nil
}

// AuthEnabled reports whether a password is configured.
func (sec Security) AuthEnabled() bool { return sec.Password != "" }

// ListenAddr joins LISTEN_ADDR (default: all interfaces) and the port.
func ListenAddr(host string, port int) string {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	return net.JoinHostPort(host, fmt.Sprint(port))
}

// NewHTTPServer wraps handler with the hardening middleware and sets timeouts.
// There is no write timeout because /api/live is a long-lived event stream.
func NewHTTPServer(addr string, handler http.Handler, sec Security) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           harden(handler, sec),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

// harden applies, in order: security headers, the unauthenticated health
// check, Basic authentication, the same-origin check for state-changing
// requests, and the body size limit.
func harden(next http.Handler, sec Security) http.Handler {
	userHash := sha256.Sum256([]byte(sec.User))
	passHash := sha256.Sum256([]byte(sec.Password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("Cache-Control", "no-store")

		if r.URL.Path == HealthPath {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			h.Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("ok\n"))
			return
		}

		if sec.AuthEnabled() {
			user, pass, ok := r.BasicAuth()
			u := sha256.Sum256([]byte(user))
			p := sha256.Sum256([]byte(pass))
			userOK := subtle.ConstantTimeCompare(u[:], userHash[:]) == 1
			passOK := subtle.ConstantTimeCompare(p[:], passHash[:]) == 1
			if !ok || !userOK || !passOK {
				h.Set("WWW-Authenticate", `Basic realm="gPhotos2Immich", charset="UTF-8"`)
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}

		if !safeMethod(r.Method) && !sameOrigin(r) {
			http.Error(w, "Cross-origin request blocked", http.StatusForbidden)
			return
		}

		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		}
		next.ServeHTTP(w, r)
	})
}

func safeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// sameOrigin blocks state-changing requests a browser sends from another site.
// Requests without browser headers (curl, Home Assistant) pass, because they
// cannot be forged by a web page; the password protects those.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return origin == ""
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}
