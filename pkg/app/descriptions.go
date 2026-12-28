package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"warreth.dev/gphotos2immich/pkg/fsutil"
)

// pendingDescription is a description update that has not been applied yet.
// Immich ignores descriptions on upload, so they are written afterwards; this
// record makes that write survive a restart.
type pendingDescription struct {
	AssetID         string `json:"assetId"`
	Account         string `json:"account,omitempty"` // album's immichAccountId; "" = primary
	Description     string `json:"description"`
	WaitForMetadata bool   `json:"waitForMetadata,omitempty"`
	Force           bool   `json:"force,omitempty"`
	// TakenAt is the capture time with its UTC offset, for files that don't say
	// which time zone they are from. Empty when there is nothing to correct.
	TakenAt string `json:"takenAt,omitempty"`
}

// pendingDescriptions is the persisted queue of description updates. Without
// it a restart drops every queued update, and the next sync finds the asset
// already in Immich and never writes its description.
type pendingDescriptions struct {
	saveMu sync.Mutex // orders saves so an older snapshot never wins
	mu     sync.Mutex
	path   string
	items  map[string]pendingDescription
	// failed holds the keys of updates that no worker has queued any more:
	// the write failed, or the in-memory queue was full.
	failed map[string]bool
	dirty  bool
	// saveBlocked is set when the existing file could not be read; saving
	// would replace updates that were never loaded.
	saveBlocked error
}

var (
	pendingRegistryMu sync.Mutex
	pendingRegistry   = map[string]*pendingDescriptions{}
)

// sharedPendingDescriptions returns the process-wide queue stored at path, so an
// app rebuilt after a config change continues the queue of the one it replaces.
func sharedPendingDescriptions(path string) (*pendingDescriptions, string, error) {
	key := path
	if abs, err := filepath.Abs(path); err == nil {
		key = abs
	}
	pendingRegistryMu.Lock()
	defer pendingRegistryMu.Unlock()
	if p, ok := pendingRegistry[key]; ok {
		return p, "", nil
	}
	p := &pendingDescriptions{path: path, items: map[string]pendingDescription{}}
	moved, err := p.load()
	if err != nil && moved == "" {
		// Unreadable: this queue refuses to save. It is not cached, so the next
		// app rebuild tries to read the file again.
		return p, "", err
	}
	pendingRegistry[key] = p
	return p, moved, err
}

func pendingKey(account, assetID string) string { return account + "\x00" + assetID }

// errQueueUnreadable means the queue is not saved because the existing file
// could not be read.
var errQueueUnreadable = errors.New("not saving pending descriptions")

// load reads the queue. An unparsable file is moved aside (its path is
// returned) so the next save cannot destroy it.
func (p *pendingDescriptions) load() (string, error) {
	data, err := os.ReadFile(p.path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		err = fmt.Errorf("read pending descriptions: %w", err)
		p.mu.Lock()
		p.saveBlocked = fmt.Errorf("%w: %v", errQueueUnreadable, err)
		p.mu.Unlock()
		return "", err
	}
	var list []pendingDescription
	if err := json.Unmarshal(data, &list); err != nil {
		moved, qErr := fsutil.Quarantine(p.path)
		if qErr != nil {
			return "", fmt.Errorf("parse pending descriptions: %v; %w", err, qErr)
		}
		return moved, fmt.Errorf("parse pending descriptions: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range list {
		if item.AssetID != "" && item.Description != "" {
			p.items[pendingKey(item.Account, item.AssetID)] = item
		}
	}
	return "", nil
}

// add records an update; a newer update for the same asset replaces the older.
func (p *pendingDescriptions) add(item pendingDescription) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.items[pendingKey(item.Account, item.AssetID)] = item
	p.dirty = true
}

// has reports whether an update for this asset is queued.
func (p *pendingDescriptions) has(account, assetID string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.items[pendingKey(account, assetID)]
	return ok
}

// done removes an update once it was applied or can never be applied. An
// update that was replaced by a newer one meanwhile is kept.
func (p *pendingDescriptions) done(item pendingDescription) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := pendingKey(item.Account, item.AssetID)
	if current, ok := p.items[key]; ok && current == item {
		delete(p.items, key)
		p.dirty = true
	}
}

// markFailed keeps an update for another attempt by the next sync cycle.
func (p *pendingDescriptions) markFailed(item pendingDescription) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := pendingKey(item.Account, item.AssetID)
	if _, ok := p.items[key]; !ok {
		return
	}
	if p.failed == nil {
		p.failed = make(map[string]bool)
	}
	p.failed[key] = true
}

// takeFailed returns the updates to attempt again and clears their mark.
func (p *pendingDescriptions) takeFailed() []pendingDescription {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []pendingDescription
	for key := range p.failed {
		if item, ok := p.items[key]; ok {
			out = append(out, item)
		}
	}
	p.failed = nil
	return out
}

// list returns the queued updates in a stable order.
func (p *pendingDescriptions) list() []pendingDescription {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]pendingDescription, 0, len(p.items))
	for _, item := range p.items {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Account != out[j].Account {
			return out[i].Account < out[j].Account
		}
		return out[i].AssetID < out[j].AssetID
	})
	return out
}

// save writes the queue when it changed.
func (p *pendingDescriptions) save() error {
	if p == nil {
		return nil
	}
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	p.mu.Lock()
	if p.saveBlocked != nil {
		err := p.saveBlocked
		p.mu.Unlock()
		return err
	}
	if !p.dirty {
		p.mu.Unlock()
		return nil
	}
	p.dirty = false
	p.mu.Unlock()
	items := p.list()
	data, err := json.MarshalIndent(items, "", "  ")
	if err == nil {
		err = fsutil.WriteFileAtomic(p.path, data, 0644)
	}
	if err != nil {
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
		return fmt.Errorf("save pending descriptions: %w", err)
	}
	return nil
}
