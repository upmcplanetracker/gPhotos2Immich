package upload

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/fsutil"
)

// State is the persistent record of what was uploaded to Google Photos.
// It is deliberately separate from the import dedup state so a repair in one
// direction cannot corrupt the other.
type State struct {
	mu   sync.Mutex
	path string
	data stateData
	// saveBlocked is set when the existing file could not be read; saving
	// would replace history that was never loaded.
	saveBlocked error
}

type stateData struct {
	Version int                    `json:"version"`
	Albums  map[string]*AlbumState `json:"albums"`
}

// AlbumState is the upload state for one Immich album.
type AlbumState struct {
	GoogleAlbumKey string                 `json:"googleAlbumKey,omitempty"`
	GoogleAlbumURL string                 `json:"googleAlbumUrl,omitempty"`
	LastSync       time.Time              `json:"lastSync,omitempty"`
	Assets         map[string]*AssetState `json:"assets"`
}

// AssetState is the upload state for one Immich asset.
type AssetState struct {
	GoogleMediaKey string    `json:"googleMediaKey,omitempty"`
	Filename       string    `json:"filename,omitempty"`
	Checksum       string    `json:"checksum,omitempty"`
	IsLivePhoto    bool      `json:"isLivePhoto,omitempty"`
	Status         string    `json:"status"` // uploaded, skipped, failed
	AddedToAlbum   bool      `json:"addedToAlbum,omitempty"`
	UploadedBy     string    `json:"uploadedBy,omitempty"` // Google account email
	UploadedAt     time.Time `json:"uploadedAt,omitempty"`
	Error          string    `json:"error,omitempty"`
}

// PendingAlbumAdd is an item that is in the Google library but not yet in the
// target album. It lets a failed shared-album add be retried without uploading
// the file again.
type PendingAlbumAdd struct {
	AssetID  string
	MediaKey string
	// UploadedBy is the Google account that uploaded the media, so the retry
	// uses that account's browser session.
	UploadedBy string
	UploadedAt time.Time
}

// NewState creates a state backed by path.
func NewState(path string) *State {
	return &State{
		path: path,
		data: stateData{Version: stateVersion, Albums: make(map[string]*AlbumState)},
	}
}

// stateVersion 2 adds AddedToAlbum. Version 1 uploaded straight into the
// album, so every uploaded entry from that version is already in it.
const stateVersion = 2

// Load reads the state file. A missing file is not an error.
func (s *State) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	content, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read upload state: %w", err)
	}
	var data stateData
	if err := json.Unmarshal(content, &data); err != nil {
		return fmt.Errorf("parse upload state: %w", err)
	}
	if data.Albums == nil {
		data.Albums = make(map[string]*AlbumState)
	}
	// Hand-edited or damaged files can hold null entries; every accessor
	// dereferences them, so drop them here instead of panicking later.
	for id, album := range data.Albums {
		if album == nil {
			delete(data.Albums, id)
			continue
		}
		if album.Assets == nil {
			album.Assets = make(map[string]*AssetState)
		}
		for assetID, asset := range album.Assets {
			if asset == nil {
				delete(album.Assets, assetID)
			}
		}
	}
	if data.Version < stateVersion {
		for _, album := range data.Albums {
			for _, asset := range album.Assets {
				if asset != nil && asset.Status == "uploaded" && asset.GoogleMediaKey != "" {
					asset.AddedToAlbum = true
				}
			}
		}
		data.Version = stateVersion
	}
	s.data = data
	return nil
}

// Save writes the state atomically and flushes it to disk.
func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.saveBlocked != nil {
		return s.saveBlocked
	}
	content, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal upload state: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path, content, 0644); err != nil {
		return fmt.Errorf("write upload state: %w", err)
	}
	return nil
}

// LoadOrQuarantine loads the state file. A file that exists but cannot be
// parsed is renamed to "<file>.corrupt-<time>" so the next Save cannot destroy
// it, and the state starts empty. The quarantine path is returned ("" when
// nothing moved). A file that cannot be read at all blocks Save.
func (s *State) LoadOrQuarantine() (string, error) {
	if _, err := os.ReadFile(s.path); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		err = fmt.Errorf("read upload state: %w", err)
		s.mu.Lock()
		s.saveBlocked = fmt.Errorf("not saving upload state: the existing file could not be read (%v)", err)
		s.mu.Unlock()
		return "", err
	}
	err := s.Load()
	if err == nil {
		return "", nil
	}
	moved, qErr := fsutil.Quarantine(s.path)
	if qErr != nil {
		return "", fmt.Errorf("%v; %w", err, qErr)
	}
	return moved, err
}

var (
	registryMu sync.Mutex
	registry   = map[string]*State{}
)

// SharedState returns the process-wide upload state for path, loading it on
// first use. App rebuilds share the instance, so a run that is still finishing
// in a replaced app and the new app never overwrite each other's entries. The
// second result is the quarantine path of a corrupt file, or "".
func SharedState(path string) (*State, string, error) {
	key := path
	if abs, err := filepath.Abs(path); err == nil {
		key = abs
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if s, ok := registry[key]; ok {
		return s, "", nil
	}
	s := NewState(path)
	moved, err := s.LoadOrQuarantine()
	if err != nil && moved == "" {
		return s, "", err
	}
	registry[key] = s
	return s, moved, err
}

// Album returns the state for one album, creating it if needed.
func (s *State) Album(albumID string) *AlbumState {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok {
		album = &AlbumState{Assets: make(map[string]*AssetState)}
		s.data.Albums[albumID] = album
	}
	if album.Assets == nil {
		album.Assets = make(map[string]*AssetState)
	}
	return album
}

// Set stores one asset state.
func (s *State) Set(albumID, assetID string, asset AssetState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok {
		album = &AlbumState{Assets: make(map[string]*AssetState)}
		s.data.Albums[albumID] = album
	}
	if album.Assets == nil {
		album.Assets = make(map[string]*AssetState)
	}
	copy := asset
	album.Assets[assetID] = &copy
}

// Get returns one asset state.
func (s *State) Get(albumID, assetID string) (AssetState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok || album.Assets == nil {
		return AssetState{}, false
	}
	asset, ok := album.Assets[assetID]
	if !ok {
		return AssetState{}, false
	}
	return *asset, true
}

// SetAlbumMeta records the resolved Google album and the last sync time.
func (s *State) SetAlbumMeta(albumID, googleKey, googleURL string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok {
		album = &AlbumState{Assets: make(map[string]*AssetState)}
		s.data.Albums[albumID] = album
	}
	album.GoogleAlbumKey = googleKey
	album.GoogleAlbumURL = googleURL
	album.LastSync = at
}

// Retarget prepares an album whose Google target was changed: what is already
// uploaded still has to get into the new album. With webAdd the known media keys
// are enough; otherwise the files are uploaded again, which gotohp answers from
// the library. It returns the number of affected assets. The target counts as
// changed only when both its key and its link differ, so one link that is read
// with two different keys does not move everything on each run.
func (s *State) Retarget(albumID, googleKey, googleURL string, webAdd bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok || album.GoogleAlbumKey == "" || album.GoogleAlbumKey == googleKey || album.GoogleAlbumURL == googleURL {
		return 0
	}
	moved := 0
	for _, asset := range album.Assets {
		if asset == nil || asset.Status != "uploaded" || !asset.AddedToAlbum {
			continue
		}
		asset.AddedToAlbum = false
		if !webAdd || asset.GoogleMediaKey == "" {
			asset.Status = "failed"
			asset.Error = "the linked Google album changed"
		}
		moved++
	}
	album.GoogleAlbumKey = googleKey
	album.GoogleAlbumURL = googleURL
	return moved
}

// PendingAlbumAdds returns uploaded assets whose album add still has to be
// retried.
func (s *State) PendingAlbumAdds(albumID string) []PendingAlbumAdd {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok || album.Assets == nil {
		return nil
	}
	pending := make([]PendingAlbumAdd, 0)
	for assetID, asset := range album.Assets {
		if asset == nil || asset.AddedToAlbum || asset.GoogleMediaKey == "" {
			continue
		}
		if asset.Status != "uploaded" {
			continue
		}
		pending = append(pending, PendingAlbumAdd{
			AssetID:    assetID,
			MediaKey:   asset.GoogleMediaKey,
			UploadedBy: asset.UploadedBy,
			UploadedAt: asset.UploadedAt,
		})
	}
	return pending
}

// MarkAdded records that an uploaded asset is now in the album.
func (s *State) MarkAdded(albumID, assetID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok || album.Assets == nil {
		return
	}
	asset, ok := album.Assets[assetID]
	if !ok {
		return
	}
	asset.AddedToAlbum = true
	asset.Error = ""
}

// AlbumSummary returns counts for the UI.
func (s *State) AlbumSummary(albumID string) (uploaded, skipped, failed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	album, ok := s.data.Albums[albumID]
	if !ok {
		return 0, 0, 0
	}
	for _, asset := range album.Assets {
		if asset == nil {
			continue
		}
		switch asset.Status {
		case "uploaded":
			uploaded++
		case "skipped":
			skipped++
		case "failed":
			failed++
		}
	}
	return uploaded, skipped, failed
}
