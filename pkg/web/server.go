package web

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/fsutil"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/redact"
	"warreth.dev/gphotos2immich/pkg/syncback"
)

const (
	maxLogSize     = 100 * 1024 // 100KB max logs stored
	maxLogLineSize = 64 * 1024  // flush a line that never terminates
)

type LogBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	pending []byte
}

var originalStdout io.Writer = os.Stdout

func (l *LogBuffer) Write(p []byte) (n int, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Redact complete lines only, so a secret split across two reads from the
	// stdout pipe is still masked as a whole.
	l.pending = append(l.pending, p...)
	for {
		idx := bytes.IndexByte(l.pending, '\n')
		if idx < 0 {
			break
		}
		line := append([]byte(nil), l.pending[:idx+1]...)
		l.pending = l.pending[idx+1:]
		l.writeRedacted(line)
	}
	if len(l.pending) > maxLogLineSize {
		line := append([]byte(nil), l.pending...)
		l.pending = l.pending[:0]
		l.writeRedacted(line)
	}
	return len(p), nil
}

// writeRedacted emits one line to the real stdout and stores it for the web
// log view. Both destinations receive the redacted form, so neither a docker
// log nor a shared /api/logs response can expose a configured secret.
func (l *LogBuffer) writeRedacted(line []byte) {
	clean := []byte(redact.String(string(line)))
	if originalStdout != nil {
		originalStdout.Write(clean)
	}
	l.buf.Write(clean)
	if l.buf.Len() > maxLogSize {
		// simple truncation: drop first half
		truncated := l.buf.Bytes()[l.buf.Len()/2:]
		l.buf.Reset()
		l.buf.Write(truncated)
	}
}

func (l *LogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending) > 0 {
		return l.buf.String() + redact.String(string(l.pending))
	}
	return l.buf.String()
}

var GlobalLogBuffer = &LogBuffer{}

//go:embed index.html
var indexHTML []byte

type Server struct {
	configPath     string
	mu             sync.Mutex
	OnConfigChange func()
	OnSyncTrigger  func()
	SyncBack       *syncback.Service
	PrivateImport  PrivateImportManager
	// LibraryLister lists a Google account's albums for the album picker.
	// Nil uses DefaultLibraryLister.
	LibraryLister LibraryLister
	library       libraryCache
	// accountsMu serializes account changes. Each one edits the live list and
	// then writes the whole list, so two at once could drop one of them.
	accountsMu sync.Mutex
	preflight  preflightHooks
	preview    previewHook
}

func NewServer(configPath string) *Server {
	return &Server{configPath: configPath}
}

// Start serves the Web UI on addr (see ListenAddr) with the hardening in
// security.go. It blocks until the server stops.
func (s *Server) Start(addr string, sec Security) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/immich/users", s.handleImmichUsers)
	mux.HandleFunc("/api/accounts", s.handleAccounts)
	mux.HandleFunc("/api/accounts/reset", s.handleResetAccounts)
	mux.HandleFunc("/api/setup/account", s.handleSetupAccount)
	mux.HandleFunc("/api/primary-profile", s.handlePrimaryProfile)
	mux.HandleFunc("/api/test-connection", s.handleTestConnection)
	mux.HandleFunc("/api/logs", s.handleLogs)
	mux.HandleFunc("/api/activity", s.handleActivity)
	mux.HandleFunc("/api/live", s.handleLive)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/sync/status", s.handleStatus)
	mux.HandleFunc("/api/sync", s.handleSync)
	mux.HandleFunc("/sync_now", s.handleSync)
	mux.HandleFunc("/api/preview", s.handlePreview)
	mux.HandleFunc("/api/google/account", s.handleGoogleAccount)
	mux.HandleFunc("/api/google/albums", s.handleGoogleAlbums)
	mux.HandleFunc("/api/google/verify", s.handleGoogleVerify)
	mux.HandleFunc("/api/google/upload", s.handleGoogleUpload)
	mux.HandleFunc("/api/google/web-session", s.handleGoogleWebSession)
	mux.HandleFunc("/api/google/private/albums", s.handlePrivateAlbums)
	mux.HandleFunc("/api/google/private/import", s.handlePrivateImport)
	mux.HandleFunc("/api/google/private/status", s.handlePrivateStatus)
	mux.HandleFunc("/api/google/private/cancel", s.handlePrivateCancel)
	mux.HandleFunc("/api/notifications/test", s.handleNotificationTest)
	mux.HandleFunc("/api/google/library/albums", s.handleLibraryAlbums)
	mux.HandleFunc("/api/google/library/add", s.handleLibraryAdd)
	mux.HandleFunc("/api/preflight", s.handlePreflight)

	srv := NewHTTPServer(addr, mux, sec)
	if sec.AuthEnabled() {
		log.Printf("Config Web UI running on http://%s (password protected)", addr)
	} else {
		log.Printf("Config Web UI running on http://%s", addr)
		log.Println("WARNING: the Web UI has no password. Anyone who can reach it can use the stored Immich keys and Google sessions. Set WEBUI_PASSWORD_FILE or WEBUI_PASSWORD.")
	}
	return srv.ListenAndServe()
}

// SetSyncBack replaces the sync-back service, used after a config reload.
func (s *Server) SetSyncBack(service *syncback.Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SyncBack = service
}

// syncBack returns the current service. Handlers use it instead of reading the
// field directly, so a config reload cannot race with an in-flight request.
func (s *Server) syncBack() *syncback.Service {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.SyncBack
}

// SetPrivateImport replaces the private import manager after a config reload.
func (s *Server) SetPrivateImport(manager PrivateImportManager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PrivateImport = manager
}

func (s *Server) privateImport() PrivateImportManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.PrivateImport
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, GlobalLogBuffer.String())
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// GET is allowed for Home Assistant, but it starts something, so another
	// website must not be able to do it with an image or a link.
	if !sameOrigin(r) {
		http.Error(w, "Cross-origin request blocked", http.StatusForbidden)
		return
	}

	if s.OnSyncTrigger != nil {
		go s.OnSyncTrigger()
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok","message":"Sync triggered"}`))
}

var cachedImmichUser string
var cachedImmichUserMu sync.Mutex

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	// Get current target album progress
	album, processed, total := progress.ActiveStatus()

	// Optionally resolve user if not known (don't block long though)
	userName := ""
	cachedImmichUserMu.Lock()
	userName = cachedImmichUser
	cachedImmichUserMu.Unlock()

	if userName == "" {
		// Read config to initialize client
		if cfg, err := config.ReadConfig(s.configPath); err == nil {
			apiURL, apiKey := strings.TrimSpace(cfg.ApiURL), strings.TrimSpace(cfg.EffectiveApiKey())
			if apiURL != "" && apiKey != "" {
				go func() {
					client := immich.NewClient(apiURL, apiKey, 1)
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if _, name, err := client.GetUser(ctx); err == nil && name != "" {
						cachedImmichUserMu.Lock()
						cachedImmichUser = name
						cachedImmichUserMu.Unlock()
					}
				}()
			}
		}
	}

	lastRun, nextRun := progress.ScheduleTimes()
	var lastRunStr, nextRunStr string
	if !lastRun.IsZero() {
		lastRunStr = lastRun.UTC().Format(time.RFC3339)
	}
	if !nextRun.IsZero() {
		nextRunStr = nextRun.UTC().Format(time.RFC3339)
	}

	resp := map[string]interface{}{
		"immichUser": userName,
		"album":      album,
		"processed":  processed,
		"total":      total,
		"lastRun":    lastRunStr,
		"nextRun":    nextRunStr,
		"activity":   progress.CurrentSnapshot(),
	}

	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch r.Method {
	case http.MethodGet:
		s.getConfig(w, r)
	case http.MethodPost:
		s.saveConfig(w, r)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	content, err := os.ReadFile(s.configPath)
	if err != nil {
		if os.IsNotExist(err) {
			content = []byte(`{"googlePhotos": []}`) // return empty structure if missing
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	// Decoded rather than sent as it is: the stored keys stay on the server.
	doc := map[string]any{}
	if len(bytes.TrimSpace(content)) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.UseNumber()
		if err := decoder.Decode(&doc); err != nil {
			http.Error(w, fmt.Sprintf("%s is not valid JSON: %v", s.configPath, err), http.StatusInternalServerError)
			return
		}
	}
	if doc == nil {
		doc = map[string]any{}
	}
	maskConfigSecrets(doc)
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) saveConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Could not read request body", http.StatusBadRequest)
		return
	}
	var newCfg config.Config
	if err := json.Unmarshal(body, &newCfg); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		http.Error(w, "The body must be a JSON object", http.StatusBadRequest)
		return
	}
	var removedAlbumKeys []string
	if value, ok := raw["removedAlbumKeys"]; ok {
		_ = json.Unmarshal(value, &removedAlbumKeys)
	}

	configFileMu.Lock()
	defer configFileMu.Unlock()

	// Read existing to keep any extra fields intact. An unreadable or
	// damaged file is never replaced: every field the form does not send
	// (accounts, credentials, notification settings) would be lost.
	existingMap, existingCfg, _, err := readConfigDocument(s.configPath)
	if err != nil {
		log.Printf("Refusing to save the configuration: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	restoreStoredSecrets(&newCfg, existingCfg)

	// The settings form may omit the API key so a saved page never overwrites
	// the stored secret with an empty value. The account defaults below can
	// replace the mirror with the default import account's key.
	apiKey := strings.TrimSpace(newCfg.ApiKey)
	if apiKey == "" {
		apiKey = existingCfg.ApiKey
	}

	// Update every submitted field exposed in the UI, preserving extra fields
	// that were added to config.json by hand. A field that was not submitted
	// keeps its stored value: a script that posts one setting must not reset
	// the album list and everything else.
	existingMap["apiKey"] = apiKey
	for key, value := range map[string]any{
		"apiURL":                 newCfg.ApiURL,
		"debug":                  newCfg.Debug,
		"workers":                newCfg.Workers,
		"albumWorkers":           newCfg.AlbumWorkers,
		"strictMetadata":         newCfg.StrictMetadata,
		"skipVideos":             newCfg.SkipVideos,
		"dataDir":                newCfg.DataDir,
		"dedupMode":              newCfg.DedupMode,
		"updateExistingMetadata": newCfg.UpdateExistingMetadata,
		"repairTimes":            newCfg.RepairTimes,
		"reuseExistingFiles":     newCfg.ReuseExistingFiles,
		"uiMode":                 newCfg.UIMode,
	} {
		if _, ok := raw[key]; ok {
			existingMap[key] = value
		}
	}
	existingMap["notifications"] = mergeNotifications(existingMap["notifications"], newCfg.Notifications, raw["notifications"])
	// Merge so fields the UI does not expose (binary and credential paths,
	// retries, auto-update) are preserved.
	if _, ok := raw["googleUpload"]; ok {
		existingMap["googleUpload"] = mergeGoogleUpload(existingMap["googleUpload"], newCfg.GoogleUpload)
	}
	if _, ok := raw["googlePhotos"]; ok {
		existingMap["googlePhotos"] = mergeAlbumList(existingCfg.GooglePhotos, newCfg.GooglePhotos, removedAlbumKeys)
	}
	// Album discovery has its own card; an omitted block keeps the stored one.
	if _, ok := raw["albumDiscovery"]; ok {
		existingMap["albumDiscovery"] = newCfg.AlbumDiscovery
	}

	// Accounts are edited on their own API, so an omitted list keeps the one on
	// disk instead of erasing every mapping.
	if _, ok := raw["accounts"]; ok {
		existingMap["accounts"] = newCfg.Accounts
	}
	// The default account pickers are independent of the account list, so an
	// omitted value keeps the stored one.
	if _, ok := raw["defaultImportAccount"]; ok {
		existingMap["defaultImportAccount"] = strings.TrimSpace(newCfg.DefaultImportAccount)
	}
	if _, ok := raw["defaultGoogleAccount"]; ok {
		existingMap["defaultGoogleAccount"] = strings.TrimSpace(newCfg.DefaultGoogleAccount)
	}

	// Read the merged document back as a typed config, then derive both
	// defaults and the connection-key mirror with the same rules ReadConfig
	// uses, so the file and the live service cannot drift apart.
	mergedBytes, err := json.Marshal(existingMap)
	if err != nil {
		http.Error(w, "Failed to serialize config", http.StatusInternalServerError)
		return
	}
	var mergedCfg config.Config
	if err := json.Unmarshal(mergedBytes, &mergedCfg); err != nil {
		http.Error(w, "Failed to read merged config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if mergedCfg.Accounts != nil {
		normalized := make([]config.AccountMapping, len(mergedCfg.Accounts))
		for i, acc := range mergedCfg.Accounts {
			normalized[i] = config.NormalizeAccount(acc)
		}
		mergedCfg.Accounts = normalized
	}
	mergedCfg.ApplyDefaults()
	writeAccountDefaults(existingMap, &mergedCfg)

	// Prettify output
	outBytes, err := json.MarshalIndent(existingMap, "", "    ")
	if err != nil {
		http.Error(w, "Failed to serialize config", http.StatusInternalServerError)
		return
	}

	// Validate the merged document before writing it. The live app refuses an
	// invalid config, so writing one would leave the file and the running
	// service out of sync while the UI reported a successful save. Connections
	// are validated by the setup flow instead, so a reset document can be saved.
	if err := mergedCfg.ValidateSettings(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if err := writeConfigFile(s.configPath, outBytes); err != nil {
		log.Printf("Failed to write config file %s: %v", s.configPath, err)
		http.Error(w, fmt.Sprintf("Failed to write config file: %v", err), http.StatusInternalServerError)
		return
	}

	// Keep the live service in step with the file. The handler already holds
	// s.mu, so read the field directly instead of calling syncBack().
	if sb := s.SyncBack; sb != nil {
		sb.SetAccounts(mergedCfg.Accounts, mergedCfg.GoogleUpload.StrictAccountMatching)
	}

	// The cached Immich user may belong to the previous credentials.
	connectionChanged := mergedCfg.ApiURL != existingCfg.ApiURL ||
		mergedCfg.EffectiveApiKey() != existingCfg.EffectiveApiKey()
	if connectionChanged {
		cachedImmichUserMu.Lock()
		cachedImmichUser = ""
		cachedImmichUserMu.Unlock()
	}

	if s.OnConfigChange != nil {
		go s.OnConfigChange()
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status": "ok"}`))
}

// ConfigJournalPath is where writeConfigFile keeps the complete new config
// while it rewrites a bind-mounted config.json in place. main sets it to a
// file in the writable data volume; RecoverConfigWrite uses it at startup. An
// empty value disables the journal.
var ConfigJournalPath = ""

// writeConfigFile replaces the config. A bind-mounted config.json cannot be
// replaced by rename, so a failed rename falls back to rewriting the existing
// file in place, journaled through ConfigJournalPath so a write that is cut
// short can be finished on the next start. The existing file mode is kept.
func writeConfigFile(path string, data []byte) error {
	return fsutil.ReplaceFile(path, data, ConfigJournalPath)
}

// RecoverConfigWrite finishes a config write that was interrupted while
// config.json was being rewritten in place. It only rewrites config.json when
// the file is a truncated copy of the journal, so a hand edit is never lost.
func RecoverConfigWrite(path string) (fsutil.RecoverResult, error) {
	if ConfigJournalPath == "" {
		return fsutil.RecoverNone, nil
	}
	return fsutil.RecoverReplace(path, ConfigJournalPath)
}

// readConfigFile reads config.json for a writer. An empty file next to a journal
// is a write that failed halfway, not a new configuration: replacing it would
// lose every key and account, which are only in the journal by then.
func readConfigFile(path string) ([]byte, error) {
	content, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(content)) > 0 || ConfigJournalPath == "" {
		return content, err
	}
	if info, statErr := os.Stat(ConfigJournalPath); statErr == nil && info.Size() > 0 {
		return nil, fmt.Errorf("%s is empty because its last write was interrupted; restart the app to finish that write from %s", path, ConfigJournalPath)
	}
	return content, nil
}

// readConfigDocument reads config.json as both a raw map (to keep fields the
// typed config does not know) and a typed config. A missing or empty file is an
// empty document. Any other read or parse error is returned: writers must not
// replace a file they could not read, or every value they do not set is lost.
func readConfigDocument(path string) (map[string]interface{}, config.Config, []byte, error) {
	var cfg config.Config
	doc := map[string]interface{}{}
	content, err := readConfigFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return doc, cfg, nil, nil
		}
		return nil, cfg, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return doc, cfg, content, nil
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		return nil, cfg, content, fmt.Errorf("%s is not valid JSON (%v); fix or remove it before saving from the Web UI", path, err)
	}
	if doc == nil {
		doc = map[string]interface{}{}
	}
	if err := json.Unmarshal(content, &cfg); err != nil {
		return nil, cfg, content, fmt.Errorf("%s does not match the config format (%v); fix it before saving from the Web UI", path, err)
	}
	return doc, cfg, content, nil
}

// mergeNotifications keeps nested notification settings the current form does
// not expose. The Immich toggles are owned by the form; an account selection
// or ntfy block that was not submitted stays as stored.
func mergeNotifications(existing interface{}, incoming config.NotificationsConfig, raw json.RawMessage) map[string]interface{} {
	merged := map[string]interface{}{}
	if stored, ok := existing.(map[string]interface{}); ok {
		for key, value := range stored {
			merged[key] = value
		}
	}
	if len(raw) == 0 {
		return merged
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sent); err != nil {
		return merged
	}
	if _, ok := sent["immich"]; ok {
		merged["immich"] = incoming.Immich
	}
	if _, ok := sent["immichAccountId"]; ok {
		merged["immichAccountId"] = incoming.ImmichAccountID
	}
	if _, ok := sent["onSyncFailed"]; ok {
		merged["onSyncFailed"] = incoming.OnSyncFailed
	}
	if _, ok := sent["onSessionExpired"]; ok {
		merged["onSessionExpired"] = incoming.OnSessionExpired
	}
	if _, ok := sent["onImportComplete"]; ok {
		merged["onImportComplete"] = incoming.OnImportComplete
	}
	if _, ok := sent["onUploadComplete"]; ok {
		merged["onUploadComplete"] = incoming.OnUploadComplete
	}
	if _, ok := sent["ntfy"]; ok {
		merged["ntfy"] = incoming.Ntfy
	}
	return merged
}

// mergeGoogleUpload keeps non-UI fields from the existing config while taking
// the values the UI owns from the request.
func mergeGoogleUpload(existing interface{}, incoming config.GoogleUploadConfig) map[string]interface{} {
	merged := map[string]interface{}{}
	if raw, ok := existing.(map[string]interface{}); ok {
		for key, value := range raw {
			merged[key] = value
		}
	}
	merged["enabled"] = incoming.Enabled
	merged["storageMode"] = incoming.StorageMode
	merged["quality"] = incoming.Quality
	merged["skipLivePhotos"] = incoming.SkipLivePhotos
	merged["reuploadDeleted"] = incoming.ReuploadDeleted
	merged["threads"] = incoming.Threads
	merged["strictAccountMatching"] = incoming.StrictAccountMatching
	return merged
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		ApiURL string `json:"apiURL"`
		ApiKey string `json:"apiKey"`
		// AccountID names the account whose stored key to test when apiKey is
		// the placeholder; without it the default import account's is used.
		AccountID string `json:"accountId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.ApiKey) == storedSecret {
		cfg, err := config.ReadConfig(s.configPath)
		if err != nil {
			http.Error(w, "Could not read configuration: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if strings.TrimSpace(req.AccountID) != "" {
			req.ApiKey = storedAccountKey(cfg.Accounts, req.AccountID)
		} else {
			req.ApiKey = cfg.EffectiveApiKey()
		}
	}
	if req.ApiURL == "" || req.ApiKey == "" {
		http.Error(w, "apiURL and apiKey are required", http.StatusBadRequest)
		return
	}

	client := immich.NewClient(req.ApiURL, req.ApiKey, 1)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	id, name, err := client.GetUserOnce(ctx)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{
		"status": "ok",
		"userId": id,
		"user":   name,
	})
}
