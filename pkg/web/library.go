package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
)

// libraryCacheTTL keeps the album list warm while the picker is open, so
// reopening it or adding a selection does not call Google again.
const libraryCacheTTL = 60 * time.Second

// LibraryLister lists every album (owned and shared) visible to the browser
// session stored in cookiesPath.
type LibraryLister func(ctx context.Context, cookiesPath string) ([]gphotosweb.Album, error)

// DefaultLibraryLister uses the Google Photos web client.
func DefaultLibraryLister(ctx context.Context, cookiesPath string) ([]gphotosweb.Album, error) {
	return gphotosweb.NewClient(cookiesPath).ListAlbums(ctx)
}

type libraryCacheEntry struct {
	albums []gphotosweb.Album
	at     time.Time
}

type libraryCache struct {
	mu      sync.Mutex
	entries map[string]libraryCacheEntry
}

func (c *libraryCache) get(path string) ([]gphotosweb.Album, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok || time.Since(entry.at) > libraryCacheTTL {
		return nil, false
	}
	return entry.albums, true
}

func (c *libraryCache) put(path string, albums []gphotosweb.Album) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]libraryCacheEntry)
	}
	c.entries[path] = libraryCacheEntry{albums: albums, at: time.Now()}
}

// LibraryAlbum is one album as shown in the picker.
type LibraryAlbum struct {
	gphotosweb.Album
	// Private is true when the album has no share link. It is synced through
	// the browser session instead of the public scraper.
	Private bool `json:"private"`
	// InSyncList is true when the album is already configured.
	InSyncList bool `json:"inSyncList"`
}

// libraryAlbums returns the album list for an account, from the cache unless
// refresh is set.
func (s *Server) libraryAlbums(ctx context.Context, cfg *config.Config, accountID string, refresh bool) ([]gphotosweb.Album, error) {
	path := cfg.WebCookiesFileFor(accountID)
	if !refresh {
		if albums, ok := s.library.get(path); ok {
			return albums, nil
		}
	}
	lister := s.LibraryLister
	if lister == nil {
		lister = DefaultLibraryLister
	}
	albums, err := lister(ctx, path)
	if err != nil {
		return nil, err
	}
	s.library.put(path, albums)
	return albums, nil
}

// readLiveConfig reads config.json for the library handlers. A missing file is
// an empty config, so the picker reports a missing session instead of a 500.
func (s *Server) readLiveConfig() *config.Config {
	cfg, err := config.ReadConfig(s.configPath)
	if err != nil || cfg == nil {
		return &config.Config{}
	}
	return cfg
}

// handleLibraryAlbums lists every Google Photos album of an account for the
// album picker: GET /api/google/library/albums?account=<id>&refresh=1
func (s *Server) handleLibraryAlbums(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.readLiveConfig()
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	albums, err := s.libraryAlbums(ctx, cfg, r.URL.Query().Get("account"), r.URL.Query().Get("refresh") == "1")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	out := make([]LibraryAlbum, 0, len(albums))
	for _, album := range albums {
		entry := libraryEntry(album, "", "")
		out = append(out, LibraryAlbum{
			Album:      album,
			Private:    strings.TrimSpace(album.ShareURL) == "",
			InSyncList: config.AlbumListContains(cfg.GooglePhotos, entry),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"albums": out})
}

// handleLibraryAdd adds picked albums to the sync list:
// POST /api/google/library/add {"account": "", "keys": [...], "syncInterval": "12h"}
func (s *Server) handleLibraryAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Account      string   `json:"account"`
		Keys         []string `json:"keys"`
		SyncInterval string   `json:"syncInterval"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body"})
		return
	}
	if len(body.Keys) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "keys is required"})
		return
	}
	interval := strings.TrimSpace(body.SyncInterval)
	if interval == "" {
		interval = "12h"
	}
	if d, err := time.ParseDuration(interval); err != nil || d <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "syncInterval is invalid"})
		return
	}

	cfg := s.readLiveConfig()
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	albums, err := s.libraryAlbums(ctx, cfg, body.Account, false)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	byKey := make(map[string]gphotosweb.Album, len(albums))
	for _, album := range albums {
		byKey[album.Key] = album
	}
	var entries []config.GooglePhotosConfig
	var unknown []string
	for _, key := range body.Keys {
		album, ok := byKey[strings.TrimSpace(key)]
		if !ok {
			unknown = append(unknown, key)
			continue
		}
		entry := libraryEntry(album, interval, body.Account)
		entry.Source = config.AlbumSourcePicker
		entries = append(entries, entry)
	}
	if len(unknown) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "albums not found in the Google library; refresh the list", "keys": unknown})
		return
	}

	added, err := AddAlbumsToConfig(s.configPath, entries)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if len(added) > 0 && s.OnConfigChange != nil {
		go s.OnConfigChange()
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": len(added), "albums": added})
}

// libraryEntry builds the sync-list entry for a Google album. Albums with a
// share link use the public scraper; the rest become private entries.
func libraryEntry(album gphotosweb.Album, interval, accountID string) config.GooglePhotosConfig {
	return config.GooglePhotosConfig{
		URL:             strings.TrimSpace(album.ShareURL),
		GoogleAlbumKey:  strings.TrimSpace(album.Key),
		AlbumName:       strings.TrimSpace(album.Title),
		SyncInterval:    interval,
		ImmichAccountID: strings.TrimSpace(accountID),
	}
}

// writeJSON writes value as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
