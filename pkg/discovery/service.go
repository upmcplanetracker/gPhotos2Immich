// Package discovery implements the optional album discovery: it periodically
// lists the albums in a Google Photos account and adds new albums that have a
// share link to the sync list.
//
// The first scan for an account records a baseline, so enabling the feature
// does not import the whole library unless AddExisting is set. Albums are
// remembered once they are added or already configured, so an album the user
// removes from the sync list is never added again.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/fsutil"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/progress"
)

// Lister lists every album visible to the browser session in cookiesPath.
type Lister func(ctx context.Context, cookiesPath string) ([]gphotosweb.Album, error)

// Persister appends entries to the config file and returns the ones added.
type Persister func(albums []config.GooglePhotosConfig) ([]config.GooglePhotosConfig, error)

// stateFile is the name of the seen-album store in the data directory.
const stateFile = "album-discovery.json"

// pollInterval is how often Run re-reads the configuration, so enabling the
// feature or changing the account takes effect within a minute.
const pollInterval = time.Minute

// state is the persisted seen-album store. Account is the cookies path of the
// scanned session; a different path starts a new baseline.
type state struct {
	Account  string    `json:"account"`
	Seen     []string  `json:"seen"`
	LastScan time.Time `json:"lastScan"`
}

// Service scans one Google account for new albums.
type Service struct {
	// Config returns the live configuration. A nil result skips the scan.
	Config func() *config.Config
	List   Lister
	// Persist writes new entries to config.json.
	Persist Persister
	// OnAdded is called after albums were added, to apply the new config.
	OnAdded func()
	Logger  *slog.Logger

	mu sync.Mutex
	// nextScan is separate from mu, which is held for a whole scan.
	nextScan atomic.Pointer[time.Time]
}

// NextScan returns when the next scan is due, or zero while discovery is
// disabled or has not scanned yet.
func (s *Service) NextScan() time.Time {
	if next := s.nextScan.Load(); next != nil {
		return *next
	}
	return time.Time{}
}

// Result reports one scan.
type Result struct {
	Baseline bool
	Albums   int
	Added    []config.GooglePhotosConfig
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// retryDelays are the waits after failed scans; then the normal interval applies
// until a scan works. One short outage used to cost a whole interval.
var retryDelays = []time.Duration{15 * time.Minute, time.Hour, 4 * time.Hour}

// wait returns the time from one scan to the next after failures failed scans.
func wait(interval time.Duration, failures int) time.Duration {
	if failures > 0 && failures <= len(retryDelays) {
		return min(retryDelays[failures-1], interval)
	}
	return interval
}

// recordedScan returns when account was last scanned successfully, from the
// state file, so a restart continues the schedule instead of scanning again. It
// is zero when that is unknown or lies in the future (the clock was changed).
func (s *Service) recordedScan(cfg *config.Config, account string) time.Time {
	data, err := os.ReadFile(filepath.Join(dataDir(cfg), stateFile))
	if err != nil {
		return time.Time{}
	}
	var st state
	if json.Unmarshal(data, &st) != nil || st.Account != account || st.LastScan.After(time.Now()) {
		return time.Time{}
	}
	return st.LastScan
}

// Run scans on the configured interval until ctx is done. It does nothing
// while discovery is disabled.
func (s *Service) Run(ctx context.Context) {
	var lastScan time.Time
	var lastAccount string
	failures := 0
	for {
		if cfg := s.Config(); cfg != nil && cfg.AlbumDiscovery.Enabled {
			account := cfg.WebCookiesFileFor(cfg.AlbumDiscovery.AccountID)
			interval := cfg.AlbumDiscovery.EffectiveInterval()
			if account != lastAccount {
				lastScan, lastAccount, failures = s.recordedScan(cfg, account), account, 0
			}
			if time.Since(lastScan) >= wait(interval, failures) {
				if _, err := s.Scan(ctx); err != nil && ctx.Err() == nil {
					s.logger().Warn("Album discovery scan failed", "error", err)
					progress.AddEvent("warn", "discovery", "Album discovery scan failed", map[string]any{"error": err.Error()})
					failures++
				} else {
					failures = 0
				}
				lastScan = time.Now()
			}
			next := lastScan.Add(wait(interval, failures))
			s.nextScan.Store(&next)
		} else {
			s.nextScan.Store(nil)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// Scan lists the account's albums once and adds new albums with a share link.
func (s *Service) Scan(ctx context.Context) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var result Result
	cfg := s.Config()
	if cfg == nil {
		return result, errors.New("configuration is not loaded")
	}
	if s.List == nil || s.Persist == nil {
		return result, errors.New("album discovery is not configured")
	}
	discovery := cfg.AlbumDiscovery
	account := cfg.WebCookiesFileFor(discovery.AccountID)
	statePath := filepath.Join(dataDir(cfg), stateFile)

	albums, err := s.List(ctx, account)
	if err != nil {
		return result, fmt.Errorf("list Google Photos albums: %w", err)
	}
	result.Albums = len(albums)

	st, damaged, err := loadState(statePath)
	if err != nil {
		return result, err
	}
	if damaged != "" {
		s.logger().Error("Album discovery state was unreadable; it was moved aside and a new baseline is recorded. Share-linked albums created since the last scan are not added automatically",
			"moved_to", damaged)
	}
	if st.Account != account {
		st = state{Account: account}
		result.Baseline = true
	}
	// Without the old state it is unknown which albums the user removed, so
	// a replacement baseline never adds anything.
	addExisting := discovery.AddExisting && damaged == ""
	seen := make(map[string]bool, len(st.Seen))
	for _, key := range st.Seen {
		seen[key] = true
	}

	var candidates []config.GooglePhotosConfig
	for _, album := range albums {
		key := strings.TrimSpace(album.Key)
		if key == "" || seen[key] {
			continue
		}
		entry := config.GooglePhotosConfig{
			URL:             strings.TrimSpace(album.ShareURL),
			GoogleAlbumKey:  key,
			AlbumName:       strings.TrimSpace(album.Title),
			SyncInterval:    discovery.EffectiveSyncInterval(),
			ImmichAccountID: strings.TrimSpace(discovery.AccountID),
			Source:          config.AlbumSourceAuto,
		}
		switch {
		case config.AlbumListContains(cfg.GooglePhotos, entry):
			seen[key] = true
		case result.Baseline && !addExisting:
			seen[key] = true
		case entry.URL == "":
			// No share link yet. Not marked seen, so it is picked up once the
			// owner creates a link.
		default:
			candidates = append(candidates, entry)
		}
	}

	if len(candidates) > 0 {
		added, err := s.Persist(candidates)
		if err != nil {
			// Keep the albums unseen so the next scan retries them.
			_ = saveState(statePath, st, seen)
			return result, fmt.Errorf("add albums to config: %w", err)
		}
		for _, entry := range candidates {
			seen[entry.GoogleAlbumKey] = true
		}
		result.Added = added
	}

	st.LastScan = time.Now().UTC()
	if err := saveState(statePath, st, seen); err != nil {
		return result, err
	}

	if result.Baseline && !addExisting {
		s.logger().Info("Album discovery recorded a baseline; only albums created from now on are added", "albums", len(albums))
		progress.AddEvent("info", "discovery", "Album discovery baseline recorded", map[string]any{"albums": len(albums)})
	}
	for _, entry := range result.Added {
		s.logger().Info("Album discovery added an album", "album", entry.AlbumName)
		progress.AddEvent("success", "discovery", "Album added automatically", map[string]any{"album": entry.AlbumName})
	}
	if len(result.Added) > 0 && s.OnAdded != nil {
		s.OnAdded()
	}
	return result, nil
}

func dataDir(cfg *config.Config) string {
	if dir := strings.TrimSpace(cfg.DataDir); dir != "" {
		return dir
	}
	return "./data"
}

// loadState reads the seen-album store. A file that cannot be parsed is moved
// aside and its new name returned; failing instead would stop discovery for
// good, because every later scan reads the same file.
func loadState(path string) (state, string, error) {
	var st state
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, "", nil
		}
		return st, "", fmt.Errorf("read album discovery state: %w", err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		moved, qErr := fsutil.Quarantine(path)
		if qErr != nil {
			return state{}, "", fmt.Errorf("parse album discovery state: %v; %w", err, qErr)
		}
		return state{}, moved, nil
	}
	return st, "", nil
}

func saveState(path string, st state, seen map[string]bool) error {
	st.Seen = st.Seen[:0]
	for key := range seen {
		st.Seen = append(st.Seen, key)
	}
	sort.Strings(st.Seen)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, data, 0600)
}
