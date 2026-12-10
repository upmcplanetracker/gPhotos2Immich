package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"warreth.dev/gphotos2immich/pkg/fsutil"
)

// SyncState maintains a persistent mapping of baseName -> assetId for dedup across container restarts.
// Assets uploaded by other clients (mobile, web) have different deviceId and originalFileName,
// so Immich's device-based search can't find them. This local cache bridges that gap.
type SyncState struct {
	mu       sync.RWMutex
	assets   map[string]string
	filePath string
	dirty    bool
	// saveMu serializes Save so an older snapshot can never be written after
	// a newer one.
	saveMu sync.Mutex
	// saveBlocked is set when the existing file could not be read; saving
	// would replace data that was never loaded.
	saveBlocked error
}

// New creates a SyncState backed by the given file path
func New(filePath string) *SyncState {
	return &SyncState{
		assets:   make(map[string]string),
		filePath: filePath,
	}
}

var (
	registryMu sync.Mutex
	registry   = map[string]*SyncState{}
)

// Shared returns the process-wide SyncState for filePath, loading it on first
// use. An app rebuilt after a configuration change gets the same instance as
// the one it replaces, so two in-memory copies of one file can never overwrite
// each other's entries. The second result is the path a corrupt file was moved
// to, or "" (see LoadOrQuarantine).
func Shared(filePath string) (*SyncState, string, error) {
	key := filePath
	if abs, err := filepath.Abs(filePath); err == nil {
		key = abs
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if s, ok := registry[key]; ok {
		return s, "", nil
	}
	s := New(filePath)
	moved, err := s.LoadOrQuarantine()
	if err != nil && moved == "" {
		// Unreadable file: this instance refuses to save. It is not cached,
		// so the next app rebuild tries to read the file again.
		return s, "", err
	}
	registry[key] = s
	return s, moved, err
}

// Load reads the state file from disk (no-op if file doesn't exist)
func (s *SyncState) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read state file: %w", err)
	}

	assets := make(map[string]string)
	if err := json.Unmarshal(data, &assets); err != nil {
		return fmt.Errorf("failed to parse state file: %w", err)
	}
	// A file holding "null" decodes to a nil map; Set would then panic.
	if assets == nil {
		assets = make(map[string]string)
	}
	s.assets = assets
	return nil
}

// LoadOrQuarantine loads the state file. When the file exists but cannot be
// parsed, it is renamed to "<file>.corrupt-<time>" and the state starts empty,
// so the next Save cannot silently destroy the only copy. It returns the
// quarantine path ("" when nothing was moved). A read error other than a
// parse error is returned unchanged and the state stays empty and clean.
func (s *SyncState) LoadOrQuarantine() (string, error) {
	if _, err := os.ReadFile(s.filePath); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		// Unreadable (permissions, I/O): nothing to quarantine, and the
		// file must not be replaced by an empty state either.
		err = fmt.Errorf("failed to read state file: %w", err)
		s.mu.Lock()
		s.saveBlocked = fmt.Errorf("not saving dedup state: the existing file could not be read (%v)", err)
		s.mu.Unlock()
		return "", err
	}
	err := s.Load()
	if err == nil {
		return "", nil
	}
	// The file is readable but not a valid state (truncated, hand-edited,
	// wrong shape). Move it aside instead of letting the next Save replace it.
	moved, qErr := fsutil.Quarantine(s.filePath)
	if qErr != nil {
		return "", fmt.Errorf("%v; %w", err, qErr)
	}
	return moved, err
}

// Save writes the state file to disk (only if dirty). The write is atomic and
// flushed, and a failed write keeps the state dirty so the next Save retries.
func (s *SyncState) Save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	if s.saveBlocked != nil {
		err := s.saveBlocked
		s.mu.Unlock()
		return err
	}
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	// Copy data under lock
	data := make(map[string]string, len(s.assets))
	for k, v := range s.assets {
		data[k] = v
	}
	s.dirty = false
	s.mu.Unlock()

	err := s.write(data)
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
	return err
}

func (s *SyncState) write(data map[string]string) error {
	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.filePath, jsonData, 0644); err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}
	return nil
}

// Get returns the asset ID for a baseName (thread-safe)
func (s *SyncState) Get(baseName string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.assets[baseName]
	return id, ok
}

// Set stores a baseName -> assetId mapping (thread-safe)
func (s *SyncState) Set(baseName, assetId string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.assets == nil {
		s.assets = make(map[string]string)
	}
	if current, ok := s.assets[baseName]; ok && current == assetId {
		return
	}
	s.assets[baseName] = assetId
	s.dirty = true
}

// AssetIDs returns the set of Immich asset IDs that were imported from Google
// Photos. The uploader uses it to avoid sending those assets back.
func (s *SyncState) AssetIDs() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make(map[string]bool, len(s.assets))
	for _, id := range s.assets {
		if id != "" {
			ids[id] = true
		}
	}
	return ids
}

// Count returns the number of cached entries
func (s *SyncState) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.assets)
}
