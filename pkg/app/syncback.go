package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/gphotos"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/notify"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/syncback"
	"warreth.dev/gphotos2immich/pkg/upload"
)

// resolveGotohpBinary finds the pinned CLI in the image or on PATH.
func resolveGotohpBinary(configured string) string {
	if configured != "" && configured != "gotohp-cli" {
		return configured
	}
	if _, err := exec.LookPath("gotohp-cli"); err == nil {
		return "gotohp-cli"
	}
	if _, err := os.Stat("/app/gotohp-cli"); err == nil {
		return "/app/gotohp-cli"
	}
	return configured
}

// NewSyncBack wires the optional Immich -> Google Photos direction from the
// configuration. It is always created so the web UI can connect an account and
// resolve tight album mappings; the per-album uploadToGoogle switch is the real
// opt-in, and GoogleUpload.Enabled only controls the automatic schedule.
func NewSyncBack(cfg *config.Config, imported upload.ImportedAssetSource, logger *slog.Logger, notifier *notify.Service, web *gphotosweb.Client) *syncback.Service {
	if logger == nil {
		logger = slog.Default()
	}

	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}

	google := gphotos.NewCLIClient(resolveGotohpBinary(cfg.EffectiveGotohpBinary()), cfg.EffectiveGotohpConfig())
	gpClient := googlephotos.NewClient(logger, cfg.EffectiveThreads())
	immichClient := immich.NewClient(cfg.ApiURL, cfg.EffectiveApiKey(), cfg.EffectiveThreads())

	// Shared with any app instance this one replaces (see upload.SharedState).
	uploadState, moved, err := upload.SharedState(filepath.Join(dataDir, "upload-state.json"))
	if err != nil {
		if moved != "" {
			logger.Error("Upload state file was unreadable; it was moved aside and a fresh state is used",
				"moved_to", moved, "error", err)
		} else {
			logger.Error("Upload state file could not be read; it is left untouched and uploads will not record progress until it can be read",
				"error", err)
		}
	}

	uploader := &upload.Service{
		Immich:           immichClient,
		Google:           google,
		State:            uploadState,
		Imported:         imported,
		SharedWriter:     web,
		Inspector:        web,
		Progress:         uploadProgressReporter{},
		Logger:           logger,
		StagingRoot:      filepath.Join(dataDir, "upload-staging"),
		GotohpConfigPath: cfg.EffectiveGotohpConfig(),
		Threads:          cfg.EffectiveThreads(),
	}

	// Uploads run every 15 minutes: one failure is one message a day.
	reported := &notify.Repeats{}
	syncbackService := syncback.New(syncback.Options{
		Google:         google,
		Resolver:       scraperResolver{client: gpClient},
		Albums:         immichAlbumLister{client: immichClient},
		Uploader:       uploader,
		Web:            web,
		WebCookiesPath: cfg.EffectiveWebCookiesFile(),
		Accounts:       cfg.Accounts,
		StrictMatching: cfg.GoogleUpload.StrictAccountMatching,
		ImmichURL:      cfg.ApiURL,
		Logger:         logger,
		OnUploadComplete: func(ctx context.Context, albumURL string, summary upload.Summary, err error) {
			if err == nil {
				reported.Clear(albumURL)
			}
			// A run cut short by a shutdown continues after the restart.
			if notifier == nil || errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				progress.AddEvent("error", "upload", "Google Photos upload failed",
					map[string]any{"album": albumURL, "error": err.Error()})
				if reported.Due(albumURL, err.Error()) && notifier.Send(ctx, notify.EventSyncFailed, "error",
					"Google Photos upload failed",
					fmt.Sprintf("%s: %v", albumURL, err),
					map[string]any{"album": albumURL}) {
					reported.Sent(albumURL, err.Error())
				}
				return
			}
			if summary.Uploaded > 0 {
				notifier.Send(ctx, notify.EventUploadComplete, "success",
					"Photos uploaded to Google Photos",
					fmt.Sprintf("%d added to %s.", summary.Uploaded, albumURL),
					map[string]any{"album": albumURL, "uploaded": summary.Uploaded})
			}
		},
	})
	// The uploader routes each asset to the Google account of its Immich
	// owner. syncback owns the mappings and the per-account web sessions.
	uploader.Resolver = syncbackService
	return syncbackService
}

// uploadProgressReporter adapts the upload service to the shared activity
// store used by the Web UI.
type uploadProgressReporter struct{}

func (uploadProgressReporter) UploadStarted(album string, total int) {
	progress.BeginUpload(album, total)
}

func (uploadProgressReporter) UploadItem(uploaded, failed bool) {
	progress.RecordUpload(uploaded, failed)
}

func (uploadProgressReporter) UploadFinished(album string, uploaded, failed int) {
	progress.FinishUpload(album, uploaded, failed)
}
