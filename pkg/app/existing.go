package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/progress"
)

// This file deals with what is in Immich already: originals that need no second
// copy, and items imported before this tool corrected their time.

// existingFile returns the Immich asset that holds the original file of an item,
// given the SHA-1 Google keeps of it, or "" when the item has to be downloaded.
func (a *App) existingFile(ctx context.Context, logger *slog.Logger, client *immich.Client, hash string) string {
	if cfg := a.Config(); cfg == nil || !cfg.ReuseExistingFiles || hash == "" {
		return ""
	}
	assetID, err := client.FindFile(ctx, hash)
	if err != nil {
		logger.Debug("Could not ask Immich for the original file; downloading the item", "error", err)
		return ""
	}
	return assetID
}

// timeRepairs is what repairTime found in one sync cycle.
type timeRepairs struct {
	mu   sync.Mutex
	seen map[string]bool // assets shown at their UTC time
	// fixed and failed count the corrections; denied is set when the API key may
	// not change assets.
	fixed, failed int
	denied        bool
	// hinted is how many wrong times the last hint named. It outlives a cycle.
	hinted int
}

func (t *timeRepairs) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen, t.fixed, t.failed, t.denied = nil, 0, 0, false
}

// claim records an asset with a wrong time. It returns false when the asset was
// already handled in this cycle, as part of another album.
func (t *timeRepairs) claim(assetID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seen[assetID] {
		return false
	}
	if t.seen == nil {
		t.seen = make(map[string]bool)
	}
	t.seen[assetID] = true
	return true
}

func (t *timeRepairs) mayWrite() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.denied
}

func (t *timeRepairs) finish(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case err == nil:
		t.fixed++
	case isPermissionError(err):
		t.denied = true
	default:
		t.failed++
	}
}

// repairTime corrects the time of an item that was imported before new imports
// got the right one: Immich shows it at its UTC time (see tookUTCForLocal). The
// indexes tell this without a request for each item. Without repairTimes such
// items are only counted, for the hint in reportTimes.
func (a *App) repairTime(ctx context.Context, logger *slog.Logger, client *immich.Client, account, assetID string, takenAt time.Time, indexes ...*immich.AssetIndex) {
	want := localTakenAt(takenAt)
	if want == "" {
		return
	}
	wrong := false
	for _, index := range indexes {
		if index != nil && showsUTC(index.ShownAt[assetID], want) {
			wrong = true
		}
	}
	// A new import whose update is still queued gets its time from there.
	if !wrong || a.pending.has(account, assetID) || !a.times.claim(assetID) {
		return
	}
	if cfg := a.Config(); cfg == nil || !cfg.RepairTimes || !a.times.mayWrite() {
		return
	}
	// The index was read at the start of the cycle, and the date may have been
	// changed in Immich since.
	asset, err := client.GetAsset(ctx, assetID)
	if err == nil {
		if !tookUTCForLocal(asset, want) {
			return
		}
		err = client.UpdateTakenAt(ctx, assetID, want)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		logger.Debug("Could not correct the time of an item", "asset_id", assetID, "error", err)
	}
	a.times.finish(err)
}

// reportTimes logs what the cycle did about wrong times. The hint to turn
// repairTimes on is repeated only when there are more of them.
func (a *App) reportTimes() {
	cfg := a.Config()
	a.times.mu.Lock()
	defer a.times.mu.Unlock()
	wrong := len(a.times.seen)
	if wrong == 0 || cfg == nil {
		return
	}
	if !cfg.RepairTimes {
		if wrong > a.times.hinted {
			a.times.hinted = wrong
			a.Logger.Info("Some items imported earlier are shown some hours off in Immich, at their UTC time; set repairTimes to correct them (web UI: Deduplication > Repair times)", "items", wrong)
			progress.AddEvent("info", "system", "Some earlier imports have the wrong time; \"Repair times\" corrects them", map[string]any{"items": wrong})
		}
		return
	}
	if a.times.fixed > 0 {
		a.Logger.Info("Corrected the time of items imported earlier", "items", a.times.fixed)
		progress.AddEvent("info", "system", "Corrected the time of earlier imports", map[string]any{"items": a.times.fixed})
	}
	if a.times.denied {
		a.Logger.Warn("The time of items imported earlier was not corrected: the Immich API key is missing the asset.update permission", "items", wrong-a.times.fixed)
	} else if a.times.failed > 0 {
		a.Logger.Warn("Could not correct the time of some items; tried again by the next sync", "items", a.times.failed)
	}
}
