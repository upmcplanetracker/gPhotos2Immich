package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// guardHarness drives hardenWithGuard with a fake clock and captured logs.
type guardHarness struct {
	t       *testing.T
	now     time.Time
	mu      sync.Mutex
	logs    []string
	guard   *loginGuard
	handler http.Handler
}

func newGuardHarness(t *testing.T, sec Security) *guardHarness {
	t.Helper()
	h := &guardHarness{t: t, now: time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)}
	h.guard = newLoginGuard(sec.MaxLoginFailures, sec.LoginLockout)
	h.guard.now = func() time.Time { return h.now }
	h.guard.logf = func(format string, args ...any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.logs = append(h.logs, fmt.Sprintf(format, args...))
	}
	h.handler = hardenWithGuard(okHandler(), sec, h.guard)
	return h
}

func defaultSec() Security {
	return Security{User: "rickined", Password: "s3cret-pass", MaxLoginFailures: 5, LoginLockout: 15 * time.Minute}
}

// do sends one request from ip. Empty user and pass send no credentials.
func (h *guardHarness) do(ip, user, pass string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.RemoteAddr = ip + ":50000"
	if user != "" || pass != "" {
		r.SetBasicAuth(user, pass)
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	return w
}

func (h *guardHarness) joinedLogs() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.logs, "\n")
}

func TestLoginGuardBrowserPromptIsNotAFailure(t *testing.T) {
	h := newGuardHarness(t, defaultSec())
	for i := 0; i < 20; i++ {
		if w := h.do("192.0.2.10", "", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("request %d = %d", i, w.Code)
		}
	}
	if logs := h.joinedLogs(); logs != "" {
		t.Fatalf("requests without credentials were logged: %s", logs)
	}
	if w := h.do("192.0.2.10", "rickined", "s3cret-pass"); w.Code != http.StatusOK {
		t.Fatalf("login after prompts = %d", w.Code)
	}
}

func TestLoginGuardLocksOutAfterMaxFailures(t *testing.T) {
	h := newGuardHarness(t, defaultSec())
	for i := 1; i <= 5; i++ {
		if w := h.do("192.0.2.10", "rickined", "guess"+fmt.Sprint(i)); w.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d", i, w.Code)
		}
	}
	// Even the right password is refused while locked out.
	w := h.do("192.0.2.10", "rickined", "s3cret-pass")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "900" {
		t.Fatalf("locked = %d Retry-After=%q", w.Code, w.Header().Get("Retry-After"))
	}
	// Another client is unaffected.
	if w := h.do("192.0.2.99", "rickined", "s3cret-pass"); w.Code != http.StatusOK {
		t.Fatalf("other client = %d", w.Code)
	}

	logs := h.joinedLogs()
	for _, want := range []string{
		`Web UI login failed user="rickined" ip=192.0.2.10 failures=1/5`,
		`Web UI login failed user="rickined" ip=192.0.2.10 failures=5/5`,
		`Web UI login locked out ip=192.0.2.10 for=15m0s lockouts=1`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log missing %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{"guess1", "guess5", "s3cret-pass"} {
		if strings.Contains(logs, secret) {
			t.Errorf("password %q was logged", secret)
		}
	}
	if strings.Count(logs, "locked out") != 1 {
		t.Errorf("lockout logged more than once:\n%s", logs)
	}
}

func TestLoginGuardLockoutExpiresAndSuccessResets(t *testing.T) {
	h := newGuardHarness(t, defaultSec())
	for i := 0; i < 5; i++ {
		h.do("192.0.2.10", "rickined", "wrong")
	}
	h.now = h.now.Add(15*time.Minute + time.Second)
	if w := h.do("192.0.2.10", "rickined", "s3cret-pass"); w.Code != http.StatusOK {
		t.Fatalf("after expiry = %d", w.Code)
	}
	// The successful login cleared the history: four more misses don't lock.
	for i := 0; i < 4; i++ {
		h.do("192.0.2.10", "rickined", "wrong")
	}
	if w := h.do("192.0.2.10", "rickined", "s3cret-pass"); w.Code != http.StatusOK {
		t.Fatalf("after reset = %d", w.Code)
	}
}

func TestLoginGuardFailuresOutsideWindowDoNotAddUp(t *testing.T) {
	h := newGuardHarness(t, defaultSec())
	for i := 0; i < 4; i++ {
		h.do("192.0.2.10", "rickined", "wrong")
	}
	h.now = h.now.Add(16 * time.Minute)
	for i := 0; i < 4; i++ {
		h.do("192.0.2.10", "rickined", "wrong")
	}
	if w := h.do("192.0.2.10", "rickined", "s3cret-pass"); w.Code != http.StatusOK {
		t.Fatalf("failures spread over two windows locked the client: %d", w.Code)
	}
}

func TestLoginGuardRepeatLockoutsDouble(t *testing.T) {
	sec := defaultSec()
	sec.LoginLockout = 10 * time.Hour
	h := newGuardHarness(t, sec)
	lockOnce := func() string {
		for i := 0; i < 5; i++ {
			h.do("192.0.2.10", "admin", "wrong")
		}
		retry := h.do("192.0.2.10", "admin", "wrong").Header().Get("Retry-After")
		h.now = h.now.Add(25 * time.Hour) // past any lockout, but...
		return retry
	}
	// ...a lockout only doubles when the previous one was within a day, so
	// keep the gap under a day for the second and third rounds.
	first := lockOnce()
	h.now = h.now.Add(-25 * time.Hour).Add(10*time.Hour + time.Second)
	second := lockOnce()
	h.now = h.now.Add(-25 * time.Hour).Add(20*time.Hour + time.Second)
	third := lockOnce()
	if first != "36000" || second != "72000" || third != "86400" {
		t.Fatalf("lockouts = %s, %s, %s; want 10h, 20h, capped 24h", first, second, third)
	}

	// After a quiet day the next lockout starts over.
	h.now = h.now.Add(48 * time.Hour)
	if got := lockOnce(); got != "36000" {
		t.Fatalf("lockout after a quiet day = %s, want 36000", got)
	}
}

func TestLoginGuardDisabledStillLogs(t *testing.T) {
	sec := defaultSec()
	sec.MaxLoginFailures = 0
	h := newGuardHarness(t, sec)
	for i := 0; i < 20; i++ {
		if w := h.do("192.0.2.10", "rickined", "wrong"); w.Code != http.StatusUnauthorized {
			t.Fatalf("request %d = %d", i, w.Code)
		}
	}
	logs := h.joinedLogs()
	if strings.Count(logs, "Web UI login failed") != 20 || strings.Contains(logs, "locked out") {
		t.Fatalf("logs:\n%s", logs)
	}
}

func TestLoginGuardHealthCheckWhileLocked(t *testing.T) {
	h := newGuardHarness(t, defaultSec())
	for i := 0; i < 5; i++ {
		h.do("192.0.2.10", "rickined", "wrong")
	}
	r := httptest.NewRequest(http.MethodGet, HealthPath, nil)
	r.RemoteAddr = "192.0.2.10:50000"
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("healthz while locked = %d", w.Code)
	}
}

func TestLoginGuardBehindTrustedProxy(t *testing.T) {
	sec := defaultSec()
	proxies, err := parseTrustedProxies("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	sec.TrustedProxies = proxies
	h := newGuardHarness(t, sec)
	send := func(xff, pass string) int {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "10.0.0.2:443"
		r.Header.Set("X-Forwarded-For", xff)
		r.SetBasicAuth("rickined", pass)
		w := httptest.NewRecorder()
		h.handler.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < 5; i++ {
		send("203.0.113.7", "wrong")
	}
	if code := send("203.0.113.7", "s3cret-pass"); code != http.StatusTooManyRequests {
		t.Fatalf("attacker behind proxy = %d", code)
	}
	// Another visitor through the same proxy is not locked out.
	if code := send("198.51.100.4", "s3cret-pass"); code != http.StatusOK {
		t.Fatalf("other visitor through the proxy = %d", code)
	}
}

func TestClientIP(t *testing.T) {
	trusted, err := parseTrustedProxies("10.0.0.0/8, 192.168.1.40, fd00::/8")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		remote  string
		xff     []string
		trusted bool
		want    string
	}{
		{name: "no proxies configured", remote: "203.0.113.7:1234", xff: []string{"1.2.3.4"}, want: "203.0.113.7"},
		{name: "untrusted peer cannot spoof", remote: "203.0.113.7:1234", xff: []string{"1.2.3.4"}, trusted: true, want: "203.0.113.7"},
		{name: "trusted peer", remote: "10.0.0.2:1234", xff: []string{"198.51.100.4"}, trusted: true, want: "198.51.100.4"},
		{name: "right-most untrusted hop", remote: "10.0.0.2:1234", xff: []string{"1.2.3.4, 198.51.100.4, 10.0.0.9"}, trusted: true, want: "198.51.100.4"},
		{name: "multiple headers", remote: "192.168.1.40:1234", xff: []string{"1.2.3.4", "198.51.100.4"}, trusted: true, want: "198.51.100.4"},
		{name: "malformed hop", remote: "10.0.0.2:1234", xff: []string{"not-an-ip"}, trusted: true, want: "10.0.0.2"},
		{name: "all hops trusted", remote: "10.0.0.2:1234", xff: []string{"10.0.0.3"}, trusted: true, want: "10.0.0.2"},
		{name: "ipv6 proxy", remote: "[fd00::1]:1234", xff: []string{"2001:db8::7"}, trusted: true, want: "2001:db8::7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remote
			for _, v := range tt.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			var networks = trusted
			if !tt.trusted {
				networks = nil
			}
			if got := clientIP(r, networks); got != tt.want {
				t.Fatalf("clientIP = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseTrustedProxiesRejectsGarbage(t *testing.T) {
	for _, bad := range []string{"10.0.0.0/33", "proxy.local", "1.2.3"} {
		if _, err := parseTrustedProxies(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSecurityFromEnvLockoutSettings(t *testing.T) {
	t.Setenv("WEBUI_PASSWORD", "x")
	t.Setenv("WEBUI_PASSWORD_FILE", "")
	t.Setenv("WEBUI_LOGIN_MAX_FAILURES", "")
	t.Setenv("WEBUI_LOGIN_LOCKOUT", "")
	t.Setenv("WEBUI_TRUSTED_PROXIES", "")
	sec, err := SecurityFromEnv()
	if err != nil || sec.MaxLoginFailures != DefaultMaxLoginFailures || sec.LoginLockout != DefaultLoginLockout || sec.TrustedProxies != nil {
		t.Fatalf("defaults: %+v %v", sec, err)
	}

	t.Setenv("WEBUI_LOGIN_MAX_FAILURES", "3")
	t.Setenv("WEBUI_LOGIN_LOCKOUT", "1h")
	t.Setenv("WEBUI_TRUSTED_PROXIES", "10.89.0.0/16")
	sec, err = SecurityFromEnv()
	if err != nil || sec.MaxLoginFailures != 3 || sec.LoginLockout != time.Hour || len(sec.TrustedProxies) != 1 {
		t.Fatalf("custom: %+v %v", sec, err)
	}

	for env, bad := range map[string]string{
		"WEBUI_LOGIN_MAX_FAILURES": "-1",
		"WEBUI_LOGIN_LOCKOUT":      "soon",
		"WEBUI_TRUSTED_PROXIES":    "nope",
	} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, bad)
			if _, err := SecurityFromEnv(); err == nil {
				t.Fatalf("%s=%s accepted", env, bad)
			}
		})
	}
}

func TestLoginGuardPrunesIdleClients(t *testing.T) {
	g := newLoginGuard(5, 15*time.Minute)
	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	g.now = func() time.Time { return now }
	g.logf = func(string, ...any) {}
	for i := 0; i < maxTrackedClients; i++ {
		g.clients[fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)] = &clientState{lastSeen: now.Add(-48 * time.Hour)}
	}
	locked := "192.0.2.50"
	g.clients[locked] = &clientState{lastSeen: now.Add(-48 * time.Hour), lockedUntil: now.Add(time.Hour)}

	g.fail("192.0.2.1", "x")
	if len(g.clients) != 2 {
		t.Fatalf("tracked clients after prune = %d, want 2", len(g.clients))
	}
	if _, ok := g.clients[locked]; !ok {
		t.Fatal("a locked-out client was pruned")
	}
}
