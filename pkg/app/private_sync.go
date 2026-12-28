package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/privateimport"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/redact"
)

// webSourceFor returns the Google Photos web client for a cookies file. It is
// a package-level hook so tests can replace it.
var webSourceFor = func(cookiesPath string) privateimport.WebSource {
	return gphotosweb.NewClient(cookiesPath)
}

// processPrivateAlbum imports a scheduled private album (one without a share
// link) through the browser session of the album's import account. It reuses
// the private import service, so originals are downloaded and items already
// imported by either the schedule or the Private albums tab are skipped.
func (a *App) processPrivateAlbum(ctx context.Context, ac config.GooglePhotosConfig, cycle *syncCycle) albumRunResult {
	cfg := a.Config()
	if cfg == nil {
		cfg = &config.Config{}
	}
	title := strings.TrimSpace(ac.AlbumName)
	if title == "" {
		title = redact.AlbumLabel("", ac.ScheduleKey())
	}
	logger := a.Logger.With("account", a.accountLabel(ac), "album_ref", redact.Ref(ac.ScheduleKey()))
	logger.Info("Syncing private Google Photos album", "title", title)

	// The album's own account owns the Immich album and the assets, and the
	// album is found or created once per cycle, never once per failed run.
	scope := a.scopeFor(ac)
	albumID, err := a.resolveAlbumID(ctx, ac, title, cycle, scope, logger)
	if err != nil {
		err = fmt.Errorf("private album import: %w", err)
		progress.FailAlbum(title, err)
		return albumRunResult{Album: title, Err: err}
	}

	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	service := &privateimport.Service{
		Web:         webSourceFor(cfg.WebCookiesFileFor(ac.ImmichAccountID)),
		Immich:      scope.client,
		State:       importState{SyncState: a.State, pending: a.pending},
		Logger:      logger,
		StagingRoot: filepath.Join(dataDir, "private-staging"),
		OnUploaded: func(assetID, description string, takenAt time.Time, duplicate bool) {
			a.queueUploadDescription(ac.ImmichAccountID, assetID, description, takenAt, duplicate)
		},
		FindFile: func(ctx context.Context, hash string) string {
			return a.existingFile(ctx, logger, scope.client, hash)
		},
	}
	if cfg.RepairTimes {
		inAlbum := a.prefetchAlbumAssets(ctx, albumID, logger, scope.client)
		service.OnKnown = func(assetID string, takenAt time.Time) {
			a.repairTime(ctx, logger, scope.client, ac.ImmichAccountID, assetID, takenAt, inAlbum)
		}
	}
	return runPrivateImport(ctx, service, privateimport.Request{
		AlbumKey:        ac.GoogleAlbumKey,
		AlbumTitle:      title,
		ImmichAlbumID:   albumID,
		ImmichAlbumName: title,
		StateNamespace:  scope.namespace,
	})
}

// runPrivateImport runs one private import and mirrors its progress onto the
// Activity page with the same calls the public album path uses.
func runPrivateImport(ctx context.Context, service *privateimport.Service, req privateimport.Request) albumRunResult {
	title := req.AlbumTitle
	started := false
	var last privateimport.Summary
	summary, err := service.Import(ctx, req, func(update privateimport.Summary) {
		if !started && update.Total > 0 {
			progress.StartAlbum(title, update.Total)
			started = true
		}
		for i := last.Imported; i < update.Imported; i++ {
			progress.RecordImport(title, true, false, false)
		}
		for i := last.Skipped; i < update.Skipped; i++ {
			progress.RecordImport(title, false, true, false)
		}
		for i := last.Failed; i < update.Failed; i++ {
			progress.RecordImport(title, false, false, true)
		}
		last = update
	})
	if err != nil {
		err = fmt.Errorf("private album import: %w", err)
		progress.FailAlbum(title, err)
		return albumRunResult{Album: title, Added: summary.Imported, Skipped: summary.Skipped, Failed: summary.Failed, Err: err}
	}
	progress.FinishAlbum(title, summary.Imported, summary.Skipped, summary.Failed)
	return albumRunResult{Album: title, Added: summary.Imported, Skipped: summary.Skipped, Failed: summary.Failed}
}
