package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// fakeUser is what GET users/me returns for one key.
type fakeUser struct {
	id, name string
	err      error
}

// fakePerms is what GET api-keys/me returns for one key.
type fakePerms struct {
	perms []string
	err   error
}

type fakeImmich struct {
	key   string
	users map[string]fakeUser
	perms map[string]fakePerms
	calls *[]string
}

func (f fakeImmich) GetUserOnce(context.Context) (string, string, error) {
	*f.calls = append(*f.calls, "user:"+f.key)
	u, ok := f.users[f.key]
	if !ok {
		return "", "", &immich.HTTPError{StatusCode: 401, Status: "401 Unauthorized", Body: `{"message":"Invalid API key"}`}
	}
	return u.id, u.name, u.err
}

func (f fakeImmich) MyAPIKeyPermissions(context.Context) ([]string, error) {
	*f.calls = append(*f.calls, "perms:"+f.key)
	p, ok := f.perms[f.key]
	if !ok {
		return []string{"all"}, nil
	}
	return p.perms, p.err
}

type fakeWebState struct {
	available bool
	err       error
}

type fakeWeb struct{ state fakeWebState }

func (f fakeWeb) Available() bool { return f.state.available }
func (f fakeWeb) Validate(context.Context) (gphotosweb.Session, error) {
	return gphotosweb.Session{}, f.state.err
}

// harness wires a Runner to fakes and an HTTP server for album links and ntfy.
type harness struct {
	users   map[string]fakeUser
	perms   map[string]fakePerms
	cookies map[string]fakeWebState
	calls   []string
	server  *httptest.Server
	logs    bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		users:   map[string]fakeUser{},
		perms:   map[string]fakePerms{},
		cookies: map[string]fakeWebState{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/share/ok", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("album")) })
	mux.HandleFunc("/share/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/share/ok?key=SECRETSHAREKEY", http.StatusFound)
	})
	mux.HandleFunc("/share/gone", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/share/broken", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "oops", http.StatusInternalServerError)
	})
	mux.HandleFunc("/ntfy-ok/v1/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"healthy":true}`))
	})
	mux.HandleFunc("/ntfy-bad/v1/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"healthy":false}`))
	})
	h.server = httptest.NewServer(mux)
	t.Cleanup(h.server.Close)
	return h
}

func (h *harness) runner(cfg *config.Config) *Runner {
	return &Runner{
		Cfg: cfg,
		NewImmich: func(apiURL, apiKey string) ImmichProbe {
			return fakeImmich{key: apiKey, users: h.users, perms: h.perms, calls: &h.calls}
		},
		NewWeb: func(path string) WebProbe { return fakeWeb{state: h.cookies[path]} },
		HTTP:   h.server.Client(),
		Logger: slog.New(slog.NewTextHandler(&h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

func findCheck(t *testing.T, r *Report, kind, target string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.Kind == kind && c.Target == target {
			return c
		}
	}
	t.Fatalf("no %s check for %q in %+v", kind, target, r.Checks)
	return Check{}
}

func baseConfig(h *harness) *config.Config {
	return &config.Config{
		ApiURL: "http://immich:2283/api",
		Accounts: []config.AccountMapping{
			{ID: "eric", Name: "Eric", ImmichUserID: "u-eric", ImmichAPIKey: "key-eric", GoogleEmail: "eric@example.com"},
			{ID: "missy", Name: "Missy", ImmichUserID: "u-missy", ImmichAPIKey: "key-missy", GoogleEmail: "missy@example.com"},
		},
		DefaultImportAccount: "eric",
		GooglePhotos: []config.GooglePhotosConfig{
			{URL: h.server.URL + "/share/ok", AlbumName: "Family", SyncInterval: "4h"},
		},
	}
}

func TestRunAllPass(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	h.users["key-missy"] = fakeUser{id: "u-missy", name: "Missy"}
	cfg := baseConfig(h)
	cfg.Notifications.Ntfy = config.NtfyConfig{Enabled: true, URL: h.server.URL + "/ntfy-ok"}
	h.cookies[cfg.WebCookiesFileFor("eric")] = fakeWebState{available: true}
	h.cookies[cfg.WebCookiesFileFor("missy")] = fakeWebState{available: true}

	report := h.runner(cfg).Run(context.Background())

	if report.Status != StatusOK || report.Fail != 0 || report.Warn != 0 {
		t.Fatalf("status = %s (%d fail, %d warn): %+v", report.Status, report.Fail, report.Warn, report.Checks)
	}
	if len(report.BlockedKeys()) != 0 {
		t.Fatalf("blocked albums = %v", report.BlockedKeys())
	}
	if c := findCheck(t, report, KindImmich, "Immich"); !strings.Contains(c.Detail, "Eric") {
		t.Fatalf("immich detail = %q", c.Detail)
	}
	findCheck(t, report, KindCookies, "Eric")
	findCheck(t, report, KindNtfy, "ntfy")
	if c := findCheck(t, report, KindAlbum, "Family"); c.Status != StatusOK {
		t.Fatalf("album = %+v", c)
	}
	// The main key is the default import account's key: users/me runs once.
	userCalls := 0
	for _, call := range h.calls {
		if call == "user:key-eric" {
			userCalls++
		}
	}
	if userCalls != 1 {
		t.Fatalf("users/me for key-eric called %d times: %v", userCalls, h.calls)
	}
}

func TestRunRejectedAccountKeyBlocksOnlyItsAlbums(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	// key-missy is unknown to the fake, so Immich answers 401.
	cfg := baseConfig(h)
	missyAlbum := config.GooglePhotosConfig{URL: h.server.URL + "/share/ok?x=1", AlbumName: "Missy's", ImmichAccountID: "missy"}
	cfg.GooglePhotos = append(cfg.GooglePhotos, missyAlbum)

	report := h.runner(cfg).Run(context.Background())

	acc := findCheck(t, report, KindAccount, "Missy")
	if acc.Status != StatusFail || !strings.Contains(acc.Detail, "Invalid API key") {
		t.Fatalf("account check = %+v", acc)
	}
	if _, blocked := report.Blocked(missyAlbum.ScheduleKey()); !blocked {
		t.Fatal("album imported by the rejected account is not blocked")
	}
	if _, blocked := report.Blocked(cfg.GooglePhotos[0].ScheduleKey()); blocked {
		t.Fatal("album of a working account is blocked")
	}
	for _, call := range h.calls {
		if call == "perms:key-missy" {
			t.Fatal("permissions were checked for a rejected key")
		}
	}
	if report.Status != StatusFail {
		t.Fatalf("status = %s", report.Status)
	}
}

func TestRunAccountKeyForWrongUser(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	h.users["key-missy"] = fakeUser{id: "u-eric", name: "Eric"}
	cfg := baseConfig(h)
	album := config.GooglePhotosConfig{URL: h.server.URL + "/share/ok?y=2", AlbumName: "Hers", ImmichAccountID: "u-missy"}
	cfg.GooglePhotos = append(cfg.GooglePhotos, album)

	report := h.runner(cfg).Run(context.Background())

	acc := findCheck(t, report, KindAccount, "Missy")
	if acc.Status != StatusFail || !strings.Contains(acc.Detail, "belongs to Eric") {
		t.Fatalf("account check = %+v", acc)
	}
	// The album names the account by its Immich user id.
	if _, blocked := report.Blocked(album.ScheduleKey()); !blocked {
		t.Fatal("album is not blocked")
	}
}

func TestRunPermissions(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	h.users["key-missy"] = fakeUser{id: "u-missy", name: "Missy"}
	h.perms["key-eric"] = fakePerms{perms: append([]string{"asset.download"}, RequiredPermissions...)}
	h.perms["key-missy"] = fakePerms{err: immich.ErrAPIKeyInfoUnsupported}
	cfg := baseConfig(h)
	cfg.Notifications.Immich = true
	cfg.GoogleUpload.Enabled = true

	report := h.runner(cfg).Run(context.Background())

	main := findCheck(t, report, KindPermissions, "Immich (main key)")
	if main.Status != StatusWarn || main.Detail != "missing permissions: notification.create" {
		t.Fatalf("main key permissions = %+v", main)
	}
	if c := findCheck(t, report, KindPermissions, "Missy"); c.Status != StatusSkipped {
		t.Fatalf("unsupported server = %+v", c)
	}
	if len(report.BlockedKeys()) != 0 {
		t.Fatal("missing permissions must not block albums")
	}
}

func TestRunPermissionsUploadDirectionNeedsDownload(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	h.perms["key-eric"] = fakePerms{perms: RequiredPermissions}
	cfg := baseConfig(h)
	cfg.Accounts = cfg.Accounts[:1]
	cfg.GooglePhotos[0].UploadToGoogle = true

	report := h.runner(cfg).Run(context.Background())

	if c := findCheck(t, report, KindPermissions, "Immich (main key)"); c.Detail != "missing permissions: asset.download" {
		t.Fatalf("permissions = %+v", c)
	}
}

func TestRunCookies(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	h.users["key-missy"] = fakeUser{id: "u-missy", name: "Missy"}
	cfg := baseConfig(h)
	cfg.Accounts = append(cfg.Accounts, config.AccountMapping{ID: "grandpa", Name: "Grandpa", GoogleEmail: "gp@example.com"})
	private := config.GooglePhotosConfig{GoogleAlbumKey: "AF1QipPRIVATE", AlbumName: "Private one", ImmichAccountID: "missy"}
	cfg.GooglePhotos = append(cfg.GooglePhotos, private)
	// Eric's session expired but no private album uses it; Missy has none
	// saved and imports a private album; Grandpa never set one up.
	h.cookies[cfg.WebCookiesFileFor("eric")] = fakeWebState{available: true, err: gphotosweb.ErrNoSession}

	report := h.runner(cfg).Run(context.Background())

	if c := findCheck(t, report, KindCookies, "Eric"); c.Status != StatusWarn || !strings.Contains(c.Detail, "rejected") {
		t.Fatalf("eric cookies = %+v", c)
	}
	if c := findCheck(t, report, KindCookies, "Missy"); c.Status != StatusFail || !strings.Contains(c.Detail, "1 private album") {
		t.Fatalf("missy cookies = %+v", c)
	}
	if c := findCheck(t, report, KindCookies, "Grandpa"); c.Status != StatusSkipped {
		t.Fatalf("grandpa cookies = %+v", c)
	}
	if _, blocked := report.Blocked(private.ScheduleKey()); !blocked {
		t.Fatal("private album without a session is not blocked")
	}
	if _, blocked := report.Blocked(cfg.GooglePhotos[0].ScheduleKey()); blocked {
		t.Fatal("public album is blocked by a cookies problem")
	}
}

func TestRunRejectedSessionBlocksPrivateAlbum(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	h.users["key-missy"] = fakeUser{id: "u-missy", name: "Missy"}
	cfg := baseConfig(h)
	private := config.GooglePhotosConfig{GoogleAlbumKey: "AF1QipKEY", AlbumName: "Private"}
	cfg.GooglePhotos = []config.GooglePhotosConfig{private}
	h.cookies[cfg.WebCookiesFileFor("")] = fakeWebState{available: true, err: gphotosweb.ErrNoSession}

	report := h.runner(cfg).Run(context.Background())

	if _, blocked := report.Blocked(private.ScheduleKey()); !blocked {
		t.Fatalf("private album not blocked: %+v", report.Checks)
	}
}

func TestRunAlbumLinks(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	cfg := baseConfig(h)
	cfg.Accounts = cfg.Accounts[:1]
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL + "/share/x?key=SECRETSHAREKEY"
	closed.Close()
	cfg.GooglePhotos = []config.GooglePhotosConfig{
		{URL: h.server.URL + "/share/redirect", AlbumName: "Redirected"},
		{URL: h.server.URL + "/share/gone?key=SECRETSHAREKEY", AlbumName: "Gone"},
		{URL: h.server.URL + "/share/broken", AlbumName: "Broken"},
		{URL: closedURL, AlbumName: "Offline"},
	}

	report := h.runner(cfg).Run(context.Background())

	want := map[string]Status{"Redirected": StatusOK, "Gone": StatusFail, "Broken": StatusWarn, "Offline": StatusWarn}
	for name, status := range want {
		if c := findCheck(t, report, KindAlbum, name); c.Status != status {
			t.Errorf("%s = %+v, want %s", name, c, status)
		}
	}
	if _, blocked := report.Blocked(cfg.GooglePhotos[1].ScheduleKey()); !blocked {
		t.Error("404 album is not blocked")
	}
	for _, i := range []int{0, 2, 3} {
		if _, blocked := report.Blocked(cfg.GooglePhotos[i].ScheduleKey()); blocked {
			t.Errorf("album %d is blocked", i)
		}
	}

	// No share URL or key reaches the report or the log.
	data, _ := json.Marshal(report)
	for _, leak := range []string{"SECRETSHAREKEY", "/share/", h.server.URL} {
		if strings.Contains(string(data), leak) {
			t.Errorf("report contains %q: %s", leak, data)
		}
		if strings.Contains(h.logs.String(), leak) {
			t.Errorf("log contains %q", leak)
		}
	}
}

func TestRunNtfy(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	cfg := baseConfig(h)
	cfg.Accounts = cfg.Accounts[:1]
	cfg.Notifications.Ntfy = config.NtfyConfig{Enabled: true, URL: h.server.URL + "/ntfy-bad"}

	report := h.runner(cfg).Run(context.Background())
	if c := findCheck(t, report, KindNtfy, "ntfy"); c.Status != StatusWarn {
		t.Fatalf("ntfy = %+v", c)
	}

	cfg.Notifications.Ntfy.Enabled = false
	report = h.runner(cfg).Run(context.Background())
	for _, c := range report.Checks {
		if c.Kind == KindNtfy {
			t.Fatalf("disabled ntfy was checked: %+v", c)
		}
	}
}

func TestRunWithoutConnection(t *testing.T) {
	h := newHarness(t)
	report := h.runner(&config.Config{}).Run(context.Background())
	if c := findCheck(t, report, KindImmich, "Immich"); c.Status != StatusFail {
		t.Fatalf("immich = %+v", c)
	}
	if report := h.runner(nil).Run(context.Background()); report.Status != StatusFail {
		t.Fatalf("nil config status = %s", report.Status)
	}
}

func TestRunNeverLogsKeysOrEmails(t *testing.T) {
	h := newHarness(t)
	h.users["key-eric"] = fakeUser{id: "u-eric", name: "Eric"}
	cfg := baseConfig(h)

	report := h.runner(cfg).Run(context.Background())
	data, _ := json.Marshal(report)
	for _, secret := range []string{"key-eric", "key-missy", "eric@example.com", "missy@example.com"} {
		if strings.Contains(string(data), secret) || strings.Contains(h.logs.String(), secret) {
			t.Errorf("%q leaked", secret)
		}
	}
}

func TestMissingPermissions(t *testing.T) {
	if got := missingPermissions([]string{"all"}, RequiredPermissions); got != nil {
		t.Fatalf("all = %v", got)
	}
	got := missingPermissions([]string{"asset.read"}, []string{"asset.read", "album.read", "album.read"})
	if strings.Join(got, ",") != "album.read" {
		t.Fatalf("missing = %v", got)
	}
}

func TestDescribeError(t *testing.T) {
	err := &immich.HTTPError{StatusCode: 400, Status: "400 Bad Request", Body: `{"message":["id must be a UUID","bad"]}`}
	if got := describeError(err); got != "400 Bad Request: id must be a UUID; bad" {
		t.Fatalf("describeError = %q", got)
	}
	if got := describeError(context.DeadlineExceeded); got != "timed out" {
		t.Fatalf("deadline = %q", got)
	}
}

// A timeout or a 5xx says nothing about a key or a session. Only a definite
// rejection may keep albums from syncing.
func TestTransientErrorsBlockNothing(t *testing.T) {
	h := newHarness(t)
	cfg := baseConfig(h)
	cfg.GooglePhotos = []config.GooglePhotosConfig{
		{URL: h.server.URL + "/share/ok", ImmichAccountID: "missy"},
		{GoogleAlbumKey: "PRIVATE"},
	}
	h.users["key-eric"] = fakeUser{id: "u-eric"}
	h.users["key-missy"] = fakeUser{err: &immich.HTTPError{StatusCode: 502, Status: "502 Bad Gateway"}}
	h.cookies[cfg.WebCookiesFileFor("")] = fakeWebState{available: true, err: context.DeadlineExceeded}
	report := h.runner(cfg).Run(context.Background())
	if keys := report.BlockedKeys(); len(keys) != 0 {
		t.Fatalf("blocked = %v, checks = %+v", keys, report.Checks)
	}
	if report.Warn < 2 {
		t.Fatalf("the failed checks must still be shown: %+v", report.Checks)
	}
}
