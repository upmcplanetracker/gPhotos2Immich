// Package preflight checks every credential and endpoint the sync depends on
// before it runs: the Immich connection, each account's Immich API key and its
// permissions, each Google browser session, every shared album link and the
// ntfy server.
//
// A failed check never stops the application. The report names the albums that
// cannot sync until the problem is fixed, and the sync loop skips only those.
// Nothing in a report or a log line exposes an API key, an email address or a
// share URL.
package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/redact"
)

// Status is the outcome of one check.
type Status string

const (
	// StatusOK means the check passed.
	StatusOK Status = "ok"
	// StatusWarn means something is off but nothing is skipped because of it.
	StatusWarn Status = "warn"
	// StatusFail means the check failed. Albums that depend on it are skipped.
	StatusFail Status = "fail"
	// StatusSkipped means the check does not apply to this configuration.
	StatusSkipped Status = "skipped"
)

// Check kinds, shown as the first column in the Web UI.
const (
	KindImmich      = "immich"
	KindAccount     = "account"
	KindPermissions = "permissions"
	KindCookies     = "cookies"
	KindAlbum       = "album"
	KindNtfy        = "ntfy"
)

// RequiredPermissions are the Immich API key permissions every import key
// needs. A key with the "all" permission satisfies every requirement.
var RequiredPermissions = []string{
	"asset.read",
	"asset.upload",
	"asset.update",
	"album.create",
	"album.read",
	"album.update",
	"albumAsset.create",
	"user.read",
}

const (
	// permissionAll is the Immich permission that grants everything.
	permissionAll = "all"
	// permissionDownload is needed when the upload direction downloads
	// originals from Immich.
	permissionDownload = "asset.download"
	// permissionNotify is needed for Immich notifications.
	permissionNotify = "notification.create"

	defaultCheckTimeout = 20 * time.Second
	defaultNtfyURL      = "https://ntfy.sh"
	maxDetailLength     = 200
	userAgent           = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"
)

// Check is the result of one preflight check.
type Check struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	// Expired is set when Google refused a saved browser session.
	Expired bool `json:"expired,omitempty"`
}

// Report is the outcome of one preflight run.
type Report struct {
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	Status     Status    `json:"status"`
	OK         int       `json:"ok"`
	Warn       int       `json:"warn"`
	Fail       int       `json:"fail"`
	Skipped    int       `json:"skipped"`
	Checks     []Check   `json:"checks"`

	// blocked maps an album's schedule key to the reason it cannot sync. Keys
	// can be share URLs, so the map is never serialized.
	blocked map[string]string
}

// Blocked reports whether the album with the given schedule key must be
// skipped, and why. A nil report blocks nothing.
func (r *Report) Blocked(scheduleKey string) (string, bool) {
	if r == nil {
		return "", false
	}
	reason, ok := r.blocked[scheduleKey]
	return reason, ok
}

// BlockedKeys returns the schedule keys of every blocked album.
func (r *Report) BlockedKeys() []string {
	if r == nil {
		return nil
	}
	keys := make([]string, 0, len(r.blocked))
	for key := range r.blocked {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (r *Report) add(check Check) {
	r.Checks = append(r.Checks, check)
	switch check.Status {
	case StatusOK:
		r.OK++
	case StatusWarn:
		r.Warn++
	case StatusFail:
		r.Fail++
	case StatusSkipped:
		r.Skipped++
	}
}

func (r *Report) block(scheduleKey, reason string) {
	if r.blocked == nil {
		r.blocked = make(map[string]string)
	}
	if _, exists := r.blocked[scheduleKey]; !exists {
		r.blocked[scheduleKey] = reason
	}
}

func (r *Report) finish() {
	r.FinishedAt = time.Now()
	switch {
	case r.Fail > 0:
		r.Status = StatusFail
	case r.Warn > 0:
		r.Status = StatusWarn
	default:
		r.Status = StatusOK
	}
}

// ImmichProbe is the part of the Immich client the checks use.
type ImmichProbe interface {
	GetUserOnce(ctx context.Context) (string, string, error)
	MyAPIKeyPermissions(ctx context.Context) ([]string, error)
}

// WebProbe is the part of the Google Photos browser-session client the
// checks use.
type WebProbe interface {
	Available() bool
	Validate(ctx context.Context) (gphotosweb.Session, error)
}

// Runner runs the checks for one configuration. Only Cfg is required; the
// other fields default to the real clients and are replaced in tests.
type Runner struct {
	Cfg       *config.Config
	NewImmich func(apiURL, apiKey string) ImmichProbe
	NewWeb    func(cookiesPath string) WebProbe
	HTTP      *http.Client
	Logger    *slog.Logger
	// Timeout bounds each individual check. Zero means 20 seconds.
	Timeout time.Duration
}

func (rn *Runner) immichProbe(apiURL, apiKey string) ImmichProbe {
	if rn.NewImmich != nil {
		return rn.NewImmich(apiURL, apiKey)
	}
	return immich.NewClient(apiURL, apiKey, 1)
}

func (rn *Runner) webProbe(path string) WebProbe {
	if rn.NewWeb != nil {
		return rn.NewWeb(path)
	}
	return gphotosweb.NewClient(path)
}

func (rn *Runner) httpClient() *http.Client {
	if rn.HTTP != nil {
		return rn.HTTP
	}
	return &http.Client{Timeout: rn.timeout()}
}

func (rn *Runner) timeout() time.Duration {
	if rn.Timeout > 0 {
		return rn.Timeout
	}
	return defaultCheckTimeout
}

func (rn *Runner) logger() *slog.Logger {
	if rn.Logger != nil {
		return rn.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// keyResult remembers the outcome of one API key so a key shared by several
// accounts is checked once.
type keyResult struct {
	userID   string
	userName string
	err      error
}

// Run executes every check and returns the report. It logs one line per check
// and a summary line.
func (rn *Runner) Run(ctx context.Context) *Report {
	report := &Report{StartedAt: time.Now()}
	cfg := rn.Cfg
	if cfg == nil {
		report.add(Check{Kind: KindImmich, Target: "Immich", Status: StatusFail, Detail: "no configuration loaded"})
		report.finish()
		rn.log(report)
		return report
	}

	keys := make(map[string]keyResult)
	blockedAccounts := make(map[string]string)

	rn.checkImmich(ctx, cfg, report, keys)
	rn.checkAccounts(ctx, cfg, report, keys, blockedAccounts)
	rn.checkPermissions(ctx, cfg, report, keys)
	rn.checkCookies(ctx, cfg, report)
	rn.checkAlbums(ctx, cfg, report, blockedAccounts)
	rn.checkNtfy(ctx, cfg, report)

	report.finish()
	rn.log(report)
	return report
}

func (rn *Runner) checkImmich(ctx context.Context, cfg *config.Config, report *Report, keys map[string]keyResult) {
	apiURL := strings.TrimSpace(cfg.ApiURL)
	key := cfg.EffectiveApiKey()
	if apiURL == "" || key == "" {
		report.add(Check{Kind: KindImmich, Target: "Immich", Status: StatusFail, Detail: "the Immich API URL or API key is not configured"})
		return
	}
	result := rn.lookupKey(ctx, apiURL, key, keys)
	if result.err != nil {
		report.add(Check{Kind: KindImmich, Target: "Immich", Status: StatusFail, Detail: "cannot connect: " + describeError(result.err)})
		return
	}
	report.add(Check{Kind: KindImmich, Target: "Immich", Status: StatusOK, Detail: "connected as " + displayName(result.userName, result.userID)})
}

func (rn *Runner) checkAccounts(ctx context.Context, cfg *config.Config, report *Report, keys map[string]keyResult, blocked map[string]string) {
	apiURL := strings.TrimSpace(cfg.ApiURL)
	for _, acc := range cfg.Accounts {
		acc = config.NormalizeAccount(acc)
		label := accountLabel(acc)
		key := strings.TrimSpace(acc.ImmichAPIKey)
		if key == "" {
			report.add(Check{Kind: KindAccount, Target: label, Status: StatusSkipped, Detail: "no Immich API key; imports for this account use the main connection"})
			continue
		}
		if apiURL == "" {
			blockAccount(blocked, acc, "the Immich API URL is not configured")
			report.add(Check{Kind: KindAccount, Target: label, Status: StatusFail, Detail: "the Immich API URL is not configured"})
			continue
		}
		result := rn.lookupKey(ctx, apiURL, key, keys)
		if result.err != nil && !immich.IsRejected(result.err) {
			// A timeout or 5xx says nothing about the key. Blocking on it
			// skipped every album of the account because Immich was still
			// starting; the sync itself retries and reports real failures.
			report.add(Check{Kind: KindAccount, Target: label, Status: StatusWarn, Detail: "could not check the Immich API key: " + describeError(result.err)})
			continue
		}
		if result.err != nil {
			reason := "Immich API key rejected: " + describeError(result.err)
			blockAccount(blocked, acc, reason)
			report.add(Check{Kind: KindAccount, Target: label, Status: StatusFail, Detail: reason})
			continue
		}
		if acc.ImmichUserID != "" && !strings.EqualFold(acc.ImmichUserID, result.userID) {
			reason := fmt.Sprintf("the Immich API key belongs to %s, not to the configured Immich user", displayName(result.userName, result.userID))
			blockAccount(blocked, acc, reason)
			report.add(Check{Kind: KindAccount, Target: label, Status: StatusFail, Detail: reason})
			continue
		}
		report.add(Check{Kind: KindAccount, Target: label, Status: StatusOK, Detail: "Immich API key works for " + displayName(result.userName, result.userID)})
	}
}

// checkPermissions checks each distinct working key once. The primary key
// also needs notification.create when Immich notifications are on.
func (rn *Runner) checkPermissions(ctx context.Context, cfg *config.Config, report *Report, keys map[string]keyResult) {
	apiURL := strings.TrimSpace(cfg.ApiURL)
	if apiURL == "" {
		return
	}
	base := append([]string(nil), RequiredPermissions...)
	if uploadDirectionEnabled(cfg) {
		base = append(base, permissionDownload)
	}

	type keyCheck struct {
		key, label string
		extra      []string
	}
	var ordered []keyCheck
	seen := make(map[string]int)
	addKey := func(key, label string, extra ...string) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		if idx, ok := seen[key]; ok {
			ordered[idx].extra = append(ordered[idx].extra, extra...)
			return
		}
		seen[key] = len(ordered)
		ordered = append(ordered, keyCheck{key: key, label: label, extra: extra})
	}

	var notify []string
	if cfg.Notifications.Immich {
		notify = []string{permissionNotify}
	}
	addKey(cfg.EffectiveApiKey(), "Immich (main key)", notify...)
	for _, acc := range cfg.Accounts {
		acc = config.NormalizeAccount(acc)
		addKey(acc.ImmichAPIKey, accountLabel(acc))
	}

	for _, kc := range ordered {
		if result, ok := keys[kc.key]; ok && result.err != nil {
			// A rejected key is already reported; its permissions are moot.
			continue
		}
		required := append(append([]string(nil), base...), kc.extra...)
		checkCtx, cancel := context.WithTimeout(ctx, rn.timeout())
		granted, err := rn.immichProbe(apiURL, kc.key).MyAPIKeyPermissions(checkCtx)
		cancel()
		switch {
		case errors.Is(err, immich.ErrAPIKeyInfoUnsupported):
			report.add(Check{Kind: KindPermissions, Target: kc.label, Status: StatusSkipped, Detail: "this Immich version does not report API key permissions"})
		case err != nil:
			report.add(Check{Kind: KindPermissions, Target: kc.label, Status: StatusWarn, Detail: "could not read the key's permissions: " + describeError(err)})
		default:
			if missing := missingPermissions(granted, required); len(missing) > 0 {
				report.add(Check{Kind: KindPermissions, Target: kc.label, Status: StatusWarn, Detail: "missing permissions: " + strings.Join(missing, ", ")})
			} else {
				report.add(Check{Kind: KindPermissions, Target: kc.label, Status: StatusOK, Detail: "all required permissions granted"})
			}
		}
	}
}

// cookieTarget is one browser-session cookies file and who depends on it.
type cookieTarget struct {
	path     string
	accounts []string
	albums   []config.GooglePhotosConfig
}

// CheckSessions only checks the saved Google browser sessions.
func (rn *Runner) CheckSessions(ctx context.Context) []Check {
	report := &Report{}
	if rn.Cfg != nil {
		rn.checkCookies(ctx, rn.Cfg, report)
	}
	return report.Checks
}

func (rn *Runner) checkCookies(ctx context.Context, cfg *config.Config, report *Report) {
	var targets []*cookieTarget
	byPath := make(map[string]*cookieTarget)
	target := func(path string) *cookieTarget {
		if t, ok := byPath[path]; ok {
			return t
		}
		t := &cookieTarget{path: path}
		byPath[path] = t
		targets = append(targets, t)
		return t
	}

	for _, acc := range cfg.Accounts {
		acc = config.NormalizeAccount(acc)
		if acc.GoogleEmail == "" && strings.TrimSpace(acc.WebCookiesFile) == "" {
			continue
		}
		t := target(cfg.WebCookiesFileFor(acc.ID))
		t.accounts = append(t.accounts, accountLabel(acc))
	}
	for _, album := range cfg.GooglePhotos {
		if !album.IsPrivate() {
			continue
		}
		t := target(cfg.WebCookiesFileFor(album.ImmichAccountID))
		t.albums = append(t.albums, album)
	}
	if cfg.AlbumDiscovery.Enabled {
		target(cfg.WebCookiesFileFor(cfg.AlbumDiscovery.AccountID))
	}

	for _, t := range targets {
		label := cookieLabel(t)
		web := rn.webProbe(t.path)
		if !web.Available() {
			if len(t.albums) > 0 {
				reason := "no Google browser session saved for the account that imports this private album"
				rn.blockAlbums(report, t.albums, reason)
				report.add(Check{Kind: KindCookies, Target: label, Status: StatusFail,
					Detail: fmt.Sprintf("no cookies saved; %s skipped until you add the session", albumCount(len(t.albums)))})
			} else {
				report.add(Check{Kind: KindCookies, Target: label, Status: StatusSkipped, Detail: "no Google browser session saved"})
			}
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, rn.timeout())
		_, err := web.Validate(checkCtx)
		cancel()
		if err == nil {
			report.add(Check{Kind: KindCookies, Target: label, Status: StatusOK, Detail: "Google accepted the browser session"})
			continue
		}
		if !errors.Is(err, gphotosweb.ErrNoSession) {
			report.add(Check{Kind: KindCookies, Target: label, Status: StatusWarn, Detail: "could not check the Google browser session: " + describeError(err)})
			continue
		}
		detail := "Google rejected the browser session (cookies expired or signed out): " + describeError(err)
		if len(t.albums) > 0 {
			rn.blockAlbums(report, t.albums, "the Google browser session for this private album was rejected")
			report.add(Check{Kind: KindCookies, Target: label, Status: StatusFail, Expired: true,
				Detail: fmt.Sprintf("%s; %s skipped", detail, albumCount(len(t.albums)))})
			continue
		}
		report.add(Check{Kind: KindCookies, Target: label, Status: StatusWarn, Detail: detail, Expired: true})
	}
}

func (rn *Runner) checkAlbums(ctx context.Context, cfg *config.Config, report *Report, blockedAccounts map[string]string) {
	for _, album := range cfg.GooglePhotos {
		label := redact.AlbumLabel(album.AlbumName, album.ScheduleKey())
		if reason, ok := accountBlockReason(blockedAccounts, album.ImmichAccountID); ok {
			report.block(album.ScheduleKey(), reason)
			report.add(Check{Kind: KindAlbum, Target: label, Status: StatusFail, Detail: "skipped: its Immich account failed the check"})
			continue
		}
		if album.IsPrivate() {
			// Covered by the cookies check of the account that imports it.
			continue
		}
		link := strings.TrimSpace(album.URL)
		if link == "" {
			continue
		}
		status, err := rn.fetchStatus(ctx, link)
		switch {
		case err != nil:
			report.add(Check{Kind: KindAlbum, Target: label, Status: StatusWarn, Detail: "could not reach the share link: " + describeError(err)})
		case status == http.StatusNotFound || status == http.StatusGone:
			reason := fmt.Sprintf("the share link returned HTTP %d (album deleted or link turned off)", status)
			report.block(album.ScheduleKey(), reason)
			report.add(Check{Kind: KindAlbum, Target: label, Status: StatusFail, Detail: reason + "; skipped"})
		case status >= 200 && status < 300:
			report.add(Check{Kind: KindAlbum, Target: label, Status: StatusOK, Detail: "share link reachable"})
		default:
			report.add(Check{Kind: KindAlbum, Target: label, Status: StatusWarn, Detail: fmt.Sprintf("the share link returned HTTP %d", status)})
		}
	}
}

func (rn *Runner) checkNtfy(ctx context.Context, cfg *config.Config, report *Report) {
	ntfy := cfg.Notifications.Ntfy
	if !ntfy.Enabled {
		return
	}
	base := strings.TrimRight(strings.TrimSpace(ntfy.URL), "/")
	if base == "" {
		base = defaultNtfyURL
	}
	checkCtx, cancel := context.WithTimeout(ctx, rn.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, base+"/v1/health", nil)
	if err != nil {
		report.add(Check{Kind: KindNtfy, Target: "ntfy", Status: StatusWarn, Detail: "invalid ntfy URL"})
		return
	}
	resp, err := rn.httpClient().Do(req)
	if err != nil {
		report.add(Check{Kind: KindNtfy, Target: "ntfy", Status: StatusWarn, Detail: "cannot reach the ntfy server: " + describeError(err)})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusOK && strings.Contains(strings.ReplaceAll(string(body), " ", ""), `"healthy":true`) {
		report.add(Check{Kind: KindNtfy, Target: "ntfy", Status: StatusOK, Detail: "ntfy server is healthy"})
		return
	}
	report.add(Check{Kind: KindNtfy, Target: "ntfy", Status: StatusWarn, Detail: fmt.Sprintf("the ntfy health check returned HTTP %d", resp.StatusCode)})
}

// lookupKey resolves the Immich user behind key, caching the result.
func (rn *Runner) lookupKey(ctx context.Context, apiURL, key string, keys map[string]keyResult) keyResult {
	if result, ok := keys[key]; ok {
		return result
	}
	checkCtx, cancel := context.WithTimeout(ctx, rn.timeout())
	defer cancel()
	id, name, err := rn.immichProbe(apiURL, key).GetUserOnce(checkCtx)
	if err == nil && strings.TrimSpace(id) == "" {
		err = errors.New("Immich returned no user for this key")
	}
	result := keyResult{userID: id, userName: name, err: err}
	keys[key] = result
	return result
}

// fetchStatus requests a share link and returns the final HTTP status after
// redirects. The body is discarded.
func (rn *Runner) fetchStatus(ctx context.Context, link string) (int, error) {
	checkCtx, cancel := context.WithTimeout(ctx, rn.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, link, nil)
	if err != nil {
		return 0, errors.New("invalid album URL")
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := rn.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, nil
}

func (rn *Runner) blockAlbums(report *Report, albums []config.GooglePhotosConfig, reason string) {
	for _, album := range albums {
		report.block(album.ScheduleKey(), reason)
	}
}

// log writes one line per check and a summary.
func (rn *Runner) log(report *Report) {
	logger := rn.logger()
	for _, check := range report.Checks {
		attrs := []any{"kind", check.Kind, "target", check.Target, "detail", check.Detail}
		switch check.Status {
		case StatusFail:
			logger.Error("Preflight check failed", attrs...)
		case StatusWarn:
			logger.Warn("Preflight check warning", attrs...)
		case StatusSkipped:
			logger.Debug("Preflight check skipped", attrs...)
		default:
			logger.Info("Preflight check passed", attrs...)
		}
	}
	logger.Info("Preflight finished", "status", string(report.Status), "ok", report.OK, "warn", report.Warn,
		"fail", report.Fail, "skipped", report.Skipped, "albums_skipped", len(report.blocked))
}

func blockAccount(blocked map[string]string, acc config.AccountMapping, reason string) {
	for _, id := range []string{acc.ID, acc.ImmichUserID} {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			blocked[id] = reason
		}
	}
}

func accountBlockReason(blocked map[string]string, accountID string) (string, bool) {
	accountID = strings.ToLower(strings.TrimSpace(accountID))
	if accountID == "" {
		return "", false
	}
	reason, ok := blocked[accountID]
	return reason, ok
}

// uploadDirectionEnabled reports whether the Immich -> Google direction can
// run, which downloads originals from Immich.
func uploadDirectionEnabled(cfg *config.Config) bool {
	if cfg.GoogleUpload.Enabled {
		return true
	}
	for _, album := range cfg.GooglePhotos {
		if album.UploadToGoogle {
			return true
		}
	}
	return false
}

// missingPermissions returns the required permissions that granted lacks.
func missingPermissions(granted, required []string) []string {
	have := make(map[string]bool, len(granted))
	for _, p := range granted {
		p = strings.TrimSpace(p)
		if p == permissionAll {
			return nil
		}
		have[p] = true
	}
	var missing []string
	seen := make(map[string]bool)
	for _, p := range required {
		if !have[p] && !seen[p] {
			missing = append(missing, p)
			seen[p] = true
		}
	}
	return missing
}

func accountLabel(acc config.AccountMapping) string {
	if acc.Name != "" {
		return acc.Name
	}
	if acc.ID != "" {
		return "account " + acc.ID
	}
	return "account"
}

func cookieLabel(t *cookieTarget) string {
	if len(t.accounts) > 0 {
		return strings.Join(t.accounts, ", ")
	}
	return "Google session (" + baseName(t.path) + ")"
}

func baseName(path string) string {
	path = strings.TrimSpace(path)
	if idx := strings.LastIndexAny(path, `/\`); idx >= 0 {
		return path[idx+1:]
	}
	return path
}

func albumCount(n int) string {
	if n == 1 {
		return "1 private album"
	}
	return fmt.Sprintf("%d private albums", n)
}

func displayName(name, id string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	if id = strings.TrimSpace(id); id != "" {
		return "user " + id
	}
	return "an unknown user"
}

// describeError turns an error into a short, log-safe sentence. URL errors
// lose their URL (it may hold a share key) and Immich errors keep only the
// status and message.
func describeError(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *immich.HTTPError
	if errors.As(err, &httpErr) {
		msg := httpErr.Status
		if m := immichMessage(httpErr.Body); m != "" {
			msg += ": " + m
		}
		return truncate(msg)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return "timed out"
		}
		return truncate(redact.String(urlErr.Err.Error()))
	}
	return truncate(redact.String(err.Error()))
}

// immichMessage extracts the "message" field from an Immich error body. The
// field is a string or, for validation errors, a list of strings.
func immichMessage(body string) string {
	var payload struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil || len(payload.Message) == 0 {
		return ""
	}
	var single string
	if err := json.Unmarshal(payload.Message, &single); err == nil {
		return single
	}
	var list []string
	if err := json.Unmarshal(payload.Message, &list); err == nil {
		return strings.Join(list, "; ")
	}
	return ""
}

func truncate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxDetailLength {
		return s[:maxDetailLength] + "..."
	}
	return s
}
