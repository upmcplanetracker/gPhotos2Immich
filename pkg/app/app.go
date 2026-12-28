package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/fsutil"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/logfmt"
	"warreth.dev/gphotos2immich/pkg/notify"
	"warreth.dev/gphotos2immich/pkg/preflight"
	"warreth.dev/gphotos2immich/pkg/privateimport"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/redact"
	"warreth.dev/gphotos2immich/pkg/state"
	"warreth.dev/gphotos2immich/pkg/syncback"
)

type App struct {
	Cfg           *config.Config
	Client        *immich.Client
	GPClient      *googlephotos.Client
	Logger        *slog.Logger
	State         *state.SyncState
	SyncBack      *syncback.Service
	PrivateImport *privateimport.Manager
	Notifier      *notify.Service
	ImmichUserID  string
	// immichUserName is the name of the Immich user behind the main key,
	// used to label log lines when no accounts are configured.
	immichUserName string
	// loggedVersion is the Immich version last written to the log.
	loggedVersion string
	syncCh        chan struct{}
	descriptionCh chan descriptionUpdate
	// pending persists queued description updates across restarts.
	pending  *pendingDescriptions
	configCh chan struct{}
	cfgMu    sync.RWMutex
	// spoolDir holds videos on their way from Google to Immich. Run sets it;
	// while empty, videos are held in memory.
	spoolDir string
	// sidecarMisses counts, per item, how often its motion video could not
	// be fetched (see retryMotionVideo).
	sidecarMu     sync.Mutex
	sidecarMisses map[string]int
	// times counts what repairTime found in the running cycle.
	times timeRepairs
	// reported remembers the album failures that were notified.
	reported notify.Repeats
	// nextSync is when the sync loop next runs an album, for the heartbeat.
	// Zero while a cycle runs or when nothing is scheduled.
	nextSync atomic.Pointer[time.Time]
	// logLevel is the Logger's level; UpdateConfig switches it when the
	// debug option changes.
	logLevel *slog.LevelVar

	// preflightRunMu serializes preflight runs; preflightMu guards the
	// fields below it.
	preflightRunMu         sync.Mutex
	preflightMu            sync.Mutex
	preflightReport        *preflight.Report
	preflightTimer         *time.Timer
	unblocked              map[string]bool
	preflightRunnerFactory func(*config.Config) *preflight.Runner
}

type descriptionUpdate struct {
	assetID         string
	description     string
	waitForMetadata bool
	force           bool
	// account is the album's immichAccountId ("" = primary). It selects the
	// client that owns the asset, also after a restart.
	account string
	// takenAt is pendingDescription.TakenAt.
	takenAt string
	// since is when a worker first found the metadata not extracted yet.
	since time.Time
	// extracted is set when there is nothing to wait for any more.
	extracted bool
}

func (u descriptionUpdate) record() pendingDescription {
	return pendingDescription{
		AssetID:         u.assetID,
		Account:         u.account,
		Description:     u.description,
		WaitForMetadata: u.waitForMetadata,
		Force:           u.force,
		TakenAt:         u.takenAt,
	}
}

func New(cfg *config.Config) (*App, error) {
	// Register the connection secrets before the first log line so every
	// handler created here masks them by default.
	redact.SetSecrets(cfg.SensitiveValues())
	level := new(slog.LevelVar)
	level.Set(logLevelFor(cfg))
	logger := newLogger(os.Stdout, level)
	workers := cfg.Workers
	if workers < 1 {
		workers = 1
	}
	client := immich.NewClient(cfg.ApiURL, cfg.EffectiveApiKey(), workers)
	gpClient := googlephotos.NewClient(logger, workers)

	// Initialize persistent dedup state
	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	// main reports the default directory, also while nothing is configured yet.
	if filepath.Clean(dataDir) != "data" {
		if problem := fsutil.DataDirProblem(dataDir); problem != "" {
			logger.Error(problem)
		}
	}
	// The state is shared with any app instance this one replaces, so two
	// in-memory copies of the file can never overwrite each other.
	syncState, moved, err := state.Shared(filepath.Join(dataDir, "sync-state.json"))
	if err != nil {
		if moved != "" {
			logger.Error("Dedup state file was unreadable; it was moved aside and a fresh state is used",
				"moved_to", moved, "error", err)
		} else {
			logger.Error("Dedup state file could not be read; it is left untouched and the state will not be saved until it can be read",
				"error", err)
		}
	}
	logger.Info("Loaded persistent dedup state", "entries", syncState.Count())
	if removed := fsutil.RemoveStaleTemp(dataDir, time.Hour); removed > 0 {
		logger.Info("Removed temporary files left by an interrupted write", "files", removed)
	}
	clearStaging(dataDir, logger)
	pending, movedPending, err := sharedPendingDescriptions(filepath.Join(dataDir, "pending-descriptions.json"))
	if err != nil {
		logger.Warn("Pending description updates could not be loaded", "moved_to", movedPending, "error", err)
	}

	application := &App{
		logLevel:      level,
		Cfg:           cfg,
		Client:        client,
		GPClient:      gpClient,
		Logger:        logger,
		State:         syncState,
		syncCh:        make(chan struct{}, 1),
		descriptionCh: make(chan descriptionUpdate, 10000),
		pending:       pending,
		configCh:      make(chan struct{}, 1),
	}
	webClient := gphotosweb.NewClient(cfg.EffectiveWebCookiesFile())
	application.Notifier = notify.New(client, cfg.Notifications, logger)
	application.applyNotificationTarget(cfg)
	application.SyncBack = NewSyncBack(cfg, syncState, logger, application.Notifier, webClient)
	application.PrivateImport = privateimport.NewManager(&privateimport.Service{
		Web:         webClient,
		Immich:      client,
		State:       importState{SyncState: syncState, pending: pending},
		Logger:      logger,
		StagingRoot: filepath.Join(dataDir, "private-staging"),
		OnUploaded: func(assetID, description string, takenAt time.Time, duplicate bool) {
			application.queueUploadDescription("", assetID, description, takenAt, duplicate)
		},
		FindFile: func(ctx context.Context, hash string) string {
			return application.existingFile(ctx, logger, client, hash)
		},
	})
	return application, nil
}

var stagingCleared sync.Map // data directories that clearStaging has handled

// clearStaging removes what a killed process left in the staging directories.
// Each album resets only its own directory, so files of an album that is no
// longer configured stayed forever. It runs once per process: a manual upload
// may outlive the app instance that a configuration change replaces.
func clearStaging(dataDir string, logger *slog.Logger) {
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	if _, done := stagingCleared.LoadOrStore(dataDir, true); done {
		return
	}
	for _, name := range []string{"private-staging", "upload-staging"} {
		if err := os.RemoveAll(filepath.Join(dataDir, name)); err != nil {
			logger.Warn("Could not remove files left by an interrupted run", "dir", name, "error", err)
		}
	}
}

// logLevelFor returns the log level the config asks for: debug when the
// "debug" option is on, info otherwise.
func logLevelFor(cfg *config.Config) slog.Level {
	if cfg != nil && cfg.Debug {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// newLogger builds the application logger with the short time format and the
// secret redaction used by every service. Passing a *slog.LevelVar lets the
// level change while the app runs.
func newLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.LevelKey {
				return slog.Attr{}
			}
			if a.Key == slog.TimeKey {
				return slog.String(slog.TimeKey, logfmt.Timestamp(a.Value.Time()))
			}
			return redact.ReplaceAttr(groups, a)
		},
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// Config returns the current configuration. A caller may keep the pointer for
// the duration of one operation: UpdateConfig replaces the pointer instead of
// mutating the previous value.
func (a *App) Config() *config.Config {
	if a == nil {
		return nil
	}
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Cfg
}

// UpdateConfig applies settings that do not need a restart. The changed
// pointer is published first; dependent services are updated afterwards so
// they never observe a half-applied configuration.
func (a *App) UpdateConfig(cfg *config.Config) {
	if a == nil || cfg == nil {
		return
	}
	// A rotated key or token must be redacted immediately, before any service
	// logs a request that uses it.
	redact.SetSecrets(cfg.SensitiveValues())
	a.cfgMu.Lock()
	a.Cfg = cfg
	a.cfgMu.Unlock()
	// The Debug logging switch applies at once, without a restart.
	if a.logLevel != nil {
		a.logLevel.Set(logLevelFor(cfg))
	}

	if a.SyncBack != nil {
		a.SyncBack.SetAccounts(cfg.Accounts, cfg.GoogleUpload.StrictAccountMatching)
	}
	if a.Notifier != nil {
		a.Notifier.SetConfig(cfg.Notifications)
	}
	a.applyNotificationTarget(cfg)

	a.wakeSyncLoop()
	a.schedulePreflight()
}

// NeedsRestart reports whether a change to one of the connection-level fields
// requires rebuilding the app. The upload thread count is fixed when the
// uploader is built, so it also needs a restart. Everything else is applied
// live.
func NeedsRestart(old, new *config.Config) bool {
	if old == nil || new == nil {
		return true
	}
	if old.ApiURL != new.ApiURL || old.EffectiveApiKey() != new.EffectiveApiKey() || old.DataDir != new.DataDir {
		return true
	}
	if old.GoogleUpload.GotohpBinary != new.GoogleUpload.GotohpBinary ||
		old.GoogleUpload.GotohpConfig != new.GoogleUpload.GotohpConfig ||
		old.GoogleUpload.WebCookiesFile != new.GoogleUpload.WebCookiesFile ||
		old.GoogleUpload.Threads != new.GoogleUpload.Threads {
		return true
	}
	return false
}

// applyNotificationTarget points the notifier at the configured Immich account
// or, when no account is selected, at the primary profile.
func (a *App) applyNotificationTarget(cfg *config.Config) {
	if a == nil || a.Notifier == nil {
		return
	}
	if cfg == nil {
		a.Notifier.SetImmichTarget(nil, "")
		return
	}
	wanted := strings.TrimSpace(cfg.Notifications.ImmichAccountID)
	if wanted == "" {
		a.cfgMu.RLock()
		userID := a.ImmichUserID
		a.cfgMu.RUnlock()
		a.Notifier.SetImmichTarget(a.Client, userID)
		return
	}
	for _, acc := range cfg.Accounts {
		if !strings.EqualFold(strings.TrimSpace(acc.ID), wanted) &&
			!strings.EqualFold(strings.TrimSpace(acc.ImmichUserID), wanted) {
			continue
		}
		key := strings.TrimSpace(acc.ImmichAPIKey)
		if key == "" {
			a.Notifier.SetImmichTarget(nil, "")
			return
		}
		a.Notifier.SetImmichTarget(immich.NewClient(cfg.ApiURL, key, 1), strings.TrimSpace(acc.ImmichUserID))
		return
	}
	a.Notifier.SetImmichTarget(nil, "")
}

// Shutdown stops work that outlives Run and flushes everything kept in
// memory: a running private import is cancelled and awaited, then the dedup
// state and the queued description updates are saved. main calls it after Run
// returns, before a replacement app is built or the process exits, so no
// background job of an old app can write over the new app's state.
func (a *App) Shutdown() {
	if a == nil {
		return
	}
	if a.PrivateImport != nil {
		a.PrivateImport.Shutdown()
	}
	a.saveProgress(a.Logger)
}

// StartSyncBack starts the automatic backward upload schedule. The schedule
// reads the live configuration on every tick, so it is always started and the
// GoogleUpload.Enabled switch inside the tick controls the work.
func (a *App) StartSyncBack(ctx context.Context) {
	if a.SyncBack == nil {
		return
	}
	a.SyncBack.StartSchedule(ctx, a.Config, 15*time.Minute)
}

// NextSync returns when the sync loop next runs an album. It is zero while a
// cycle is running and when no album is scheduled.
func (a *App) NextSync() time.Time {
	if a == nil {
		return time.Time{}
	}
	if next := a.nextSync.Load(); next != nil {
		return *next
	}
	return time.Time{}
}

// earliestRun returns the soonest time in a schedule, or zero when empty.
func earliestRun(schedule map[string]time.Time) time.Time {
	var earliest time.Time
	for _, next := range schedule {
		if earliest.IsZero() || next.Before(earliest) {
			earliest = next
		}
	}
	return earliest
}

// TriggerSync requests an immediate sync of all albums outside the schedule
func (a *App) TriggerSync() {
	select {
	case a.syncCh <- struct{}{}:
	default:
	}
}

// queueDescription schedules an asset description update without blocking the
// upload workers. Immich v3 ignores the description field on upload and its
// metadata-extraction job can overwrite a description written too early, so
// updates are applied asynchronously after extraction has finished.
func (a *App) queueDescription(update descriptionUpdate) {
	if update.assetID == "" || update.description == "" {
		return
	}
	// Recorded first, so a restart before the worker gets to it does not
	// lose it. The record is removed when the update is done.
	a.pending.add(update.record())
	select {
	case a.descriptionCh <- update:
	default:
		a.Logger.Debug("Description update queue is full; retried by the next sync", "asset_id", update.assetID)
		a.pending.markFailed(update.record())
	}
}

// requeuePendingDescriptions hands the updates left by a previous run to the
// description workers.
func (a *App) requeuePendingDescriptions() {
	items := a.pending.list()
	if len(items) == 0 {
		return
	}
	a.Logger.Info("Resuming description updates from the previous run", "count", len(items))
	a.enqueueDescriptions(items)
}

// enqueueDescriptions hands recorded updates to the workers. What does not fit
// in the queue is retried by the next sync.
func (a *App) enqueueDescriptions(items []pendingDescription) {
	for _, item := range items {
		update := descriptionUpdate{
			assetID:         item.AssetID,
			description:     item.Description,
			waitForMetadata: item.WaitForMetadata,
			force:           item.Force,
			account:         item.Account,
			takenAt:         item.TakenAt,
		}
		select {
		case a.descriptionCh <- update:
		default:
			a.pending.markFailed(item)
		}
	}
}

// clientForAccount returns the Immich client for an album's immichAccountId.
func (a *App) clientForAccount(account string) *immich.Client {
	if account == "" {
		return a.Client
	}
	if client := a.immichClientFor(config.GooglePhotosConfig{ImmichAccountID: account}); client != nil {
		return client
	}
	return a.Client
}

func (a *App) descriptionWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case update := <-a.descriptionCh:
			if a.extractionPending(ctx, &update) {
				// Behind the other updates; it stays recorded for a restart.
				select {
				case a.descriptionCh <- update:
				default:
					a.pending.markFailed(update.record())
				}
				continue
			}
			if a.applyDescriptionUpdate(ctx, update) {
				a.pending.done(update.record())
			} else {
				a.pending.markFailed(update.record())
			}
		}
	}
}

// How long a worker waits for Immich to extract the metadata of one asset before
// it goes on with the others, and how long an update is put back before it is
// written anyway. Variables so tests can shorten them.
var (
	extractionWait   = 30 * time.Second
	extractionGiveUp = time.Hour
	extractionPoll   = 500 * time.Millisecond
)

// extractionPending waits for Immich to extract the asset's metadata and reports
// whether the update has to wait longer. A description written before that is
// overwritten by the extraction. After a large import Immich needs far longer
// than one wait, so the update is put back in the queue.
func (a *App) extractionPending(ctx context.Context, update *descriptionUpdate) bool {
	if !update.waitForMetadata {
		return false
	}
	if update.since.IsZero() {
		update.since = time.Now()
	}
	client := a.clientForAccount(update.account)
	deadline := time.Now().Add(extractionWait)
	for {
		asset, err := client.GetAsset(ctx, update.assetID)
		if err != nil || asset.HasMetadata || time.Since(update.since) >= extractionGiveUp {
			// An error is handled where the description is written.
			update.extracted = err == nil
			return false
		}
		if !time.Now().Before(deadline) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(extractionPoll):
		}
	}
}

func isPermissionError(err error) bool {
	var httpErr *immich.HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden
}

// applyDescriptionUpdate writes one description. It reports whether the
// update is finished: applied, deliberately skipped, or impossible (asset
// gone, missing permission). A transient failure or shutdown returns false so
// the persisted record is retried on the next start.
func (a *App) applyDescriptionUpdate(ctx context.Context, update descriptionUpdate) bool {
	client := a.clientForAccount(update.account)
	if update.waitForMetadata && !update.extracted {
		deadline := time.Now().Add(30 * time.Second)
		for {
			asset, err := client.GetAsset(ctx, update.assetID)
			if err == nil && asset.HasMetadata {
				break
			}
			var httpErr *immich.HTTPError
			if errors.As(err, &httpErr) && assetGone(httpErr) {
				return true
			}
			if time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	takenAt := ""
	if !update.force || update.takenAt != "" {
		asset, err := client.GetAsset(ctx, update.assetID)
		if err == nil {
			current := asset.ExifInfo.Description
			if !update.force && current != "" && current != update.description && !strings.Contains(current, "Source Album:") {
				a.Logger.Debug("Leaving user-edited description untouched", "asset_id", update.assetID)
				return true
			}
			if asset.HasMetadata && update.takenAt != "" && tookUTCForLocal(asset, update.takenAt) {
				takenAt = update.takenAt
			}
		}
	}

	err := client.UpdateAsset(ctx, update.assetID, update.description, takenAt)
	if err != nil && takenAt != "" && immich.IsRejected(err) && !immich.IsUnserved(err) {
		// Don't lose the description over a date this Immich doesn't take.
		err = client.UpdateAsset(ctx, update.assetID, update.description, "")
	}
	if err != nil {
		if isPermissionError(err) {
			a.Logger.Warn("Immich API key is missing the asset.update permission; descriptions and live-photo links cannot be updated",
				"asset_id", update.assetID, "error", err)
			return true
		}
		var httpErr *immich.HTTPError
		if errors.As(err, &httpErr) && assetGone(httpErr) {
			a.Logger.Debug("Asset is no longer available; dropping its description update", "asset_id", update.assetID, "error", err)
			return true
		}
		if ctx.Err() == nil {
			a.Logger.Warn("Failed to update asset description; retried by the next sync", "asset_id", update.assetID, "error", err)
		}
		return false
	}
	return true
}

// assetGone reports whether Immich says an asset does not exist. It answers
// 400 ("Not found or no asset.update access") rather than 404 for that. A 404
// for a route it doesn't serve, as in maintenance mode, says nothing about the
// asset; dropping the update then would lose the description.
func assetGone(err *immich.HTTPError) bool {
	return err.StatusCode == http.StatusBadRequest || (err.StatusCode == http.StatusNotFound && !err.Unserved())
}

// importState is the dedup state of a private import. Its Save writes the
// queued description updates first: once an item is in the saved dedup state
// it is never uploaded again, so an update lost after that is lost for good.
type importState struct {
	*state.SyncState
	pending *pendingDescriptions
}

func (s importState) Save() error { return saveInOrder(s.pending, s.SyncState) }

// saveInOrder writes the description queue and then the dedup state. When the
// queue cannot be written, the dedup state is not either: importing the items
// again repeats work, but nothing is lost. A queue file that cannot be read
// does not get better by waiting, so then the state is saved regardless.
func saveInOrder(pending *pendingDescriptions, dedup *state.SyncState) error {
	err := pending.save()
	if err != nil && !errors.Is(err, errQueueUnreadable) {
		return err
	}
	return errors.Join(err, dedup.Save())
}

// saveProgress persists the queued description updates and the dedup state, in
// that order (see importState).
func (a *App) saveProgress(logger *slog.Logger) {
	if err := saveInOrder(a.pending, a.State); err != nil {
		logger.Warn("Could not save the import progress; it is saved again with the next items", "error", err)
	}
}

// recoverDescription queues the description of an asset that this tool uploaded
// but never recorded: the process was killed in between. Later syncs find the
// asset in Immich and would leave it without a description for good.
func (a *App) recoverDescription(account, stateKey, assetID string, p googlephotos.Photo, albumTitle, albumURL string, globalAssets *immich.AssetIndex) {
	if _, recorded := a.State.Get(stateKey); recorded || globalAssets == nil {
		return
	}
	if current, listed := globalAssets.Descriptions[assetID]; !listed || current != "" {
		return
	}
	a.queueDescription(descriptionUpdate{
		assetID:         assetID,
		description:     buildDescription(p, albumTitle, albumURL),
		waitForMetadata: true,
		account:         account,
		takenAt:         localTakenAt(p.TakenAt),
	})
}

func (a *App) queueUploadDescription(account, assetID, description string, takenAt time.Time, isDup bool) {
	if description == "" || assetID == "" {
		return
	}
	if cfg := a.Config(); isDup && (cfg == nil || !cfg.UpdateExistingMetadata) {
		return
	}
	update := descriptionUpdate{
		assetID:         assetID,
		description:     description,
		waitForMetadata: !isDup,
		force:           !isDup,
		account:         account,
	}
	if !isDup {
		update.takenAt = localTakenAt(takenAt)
	}
	a.queueDescription(update)
}

// localTakenAt formats a capture time with its UTC offset for Immich. It returns
// "" when Google gave no time zone, or UTC: Immich assumes that by itself.
func localTakenAt(t time.Time) string {
	if _, offset := t.Zone(); t.IsZero() || offset == 0 {
		return ""
	}
	return t.Format(takenAtLayout)
}

const (
	takenAtLayout = "2006-01-02T15:04:05-07:00"
	// Cameras note the start or the end of a video, so the two times differ a bit.
	sameTakenTime = 2 * time.Minute
)

// tookUTCForLocal reports whether Immich shows an asset at its UTC time because
// the file doesn't name a time zone. Videos never do, unless they hold a
// location. In New York a video of 8 pm was filed under the next day.
//
// Any other difference is left alone: the file's own date and zone, and a date
// changed in Immich, go before what Google says.
func tookUTCForLocal(asset *immich.Asset, takenAt string) bool {
	return immich.IsUTC(asset.ExifInfo.TimeZone) && showsUTC(asset.LocalDateTime, takenAt)
}

// showsUTC reports whether the time shown in the timeline is the UTC time of
// takenAt.
func showsUTC(shown, takenAt string) bool {
	want, err := time.Parse(takenAtLayout, takenAt)
	if err != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, shown)
	return err == nil && at.Sub(want.UTC()).Abs() <= sameTakenTime
}

func (a *App) maybeQueueDescription(account, assetID string, p googlephotos.Photo, albumTitle, albumURL string, globalAssets *immich.AssetIndex) {
	cfg := a.Config()
	if cfg == nil || !cfg.UpdateExistingMetadata || assetID == "" {
		return
	}
	description := buildDescription(p, albumTitle, albumURL)
	if description == "" {
		return
	}
	if globalAssets != nil {
		if current, ok := globalAssets.Descriptions[assetID]; ok && descriptionAlreadySet(current, p.Photographer) {
			return
		}
	}
	a.queueDescription(descriptionUpdate{
		assetID:     assetID,
		description: description,
		account:     account,
	})
}

func descriptionAlreadySet(current, photographer string) bool {
	if current == "" {
		return false
	}
	if !strings.Contains(current, "Source Album:") {
		// A custom caption is left untouched by updateExistingMetadata.
		return true
	}
	if photographer == "" {
		return true
	}
	return strings.Contains(current, "Photographer: "+photographer)
}

func buildDescription(p googlephotos.Photo, albumTitle, albumURL string) string {
	parts := make([]string, 0, 3)
	if p.Description != "" {
		parts = append(parts, p.Description)
	}
	if p.Photographer != "" {
		parts = append(parts, "Photographer: "+p.Photographer)
	}
	parts = append(parts, fmt.Sprintf("Source Album: %s (%s)", albumTitle, albumURL))
	return strings.Join(parts, "\n\n")
}

const (
	immichConnectInitialDelay = 2 * time.Second
	immichConnectMaxDelay     = 30 * time.Second
)

// waitForImmich waits for Immich to accept requests. The sync container is
// often started at the same time as Immich, which then still needs to boot, so
// connection failures are retried with backoff instead of aborting startup.
// Client errors (bad API key, wrong URL) are returned immediately because
// retrying them cannot succeed.
func (a *App) waitForImmich(ctx context.Context) (string, string, error) {
	delay := immichConnectInitialDelay
	for attempt := 1; ; attempt++ {
		id, name, err := a.Client.GetUser(ctx)
		if err == nil {
			return id, name, nil
		}
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if isPermanentImmichError(err) {
			return "", "", err
		}

		a.Logger.Warn("Immich is not reachable yet, retrying",
			"attempt", attempt,
			"retry_in", delay.Round(time.Second),
			"error", err,
		)

		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(delay):
		}

		delay *= 2
		if delay > immichConnectMaxDelay {
			delay = immichConnectMaxDelay
		}
	}
}

// logImmichVersion reads Immich's version, which selects the API to use, and logs
// both when they are new. Only the sync loop calls it.
func (a *App) logImmichVersion(ctx context.Context) {
	version, err := a.Client.ServerVersion(ctx)
	if err != nil {
		if a.loggedVersion == "" && ctx.Err() == nil {
			a.loggedVersion = "unknown"
			a.Logger.Warn("Could not read Immich's version; the API is chosen by how Immich answers", "error", err)
		}
		return
	}
	if a.loggedVersion == version.String() {
		return
	}
	a.loggedVersion = version.String()
	a.Logger.Info("Immich version", "version", version.String(), "api", version.API().String())
	if !version.AtLeast(4, 0) {
		a.Logger.Info("Note: this Immich is older than version 4; consider updating it", "version", version.String())
	}
}

// isPermanentImmichError reports whether retrying the request cannot help,
// for example when the API key is rejected or the API URL does not exist.
func isPermanentImmichError(err error) bool {
	var httpErr *immich.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.StatusCode >= 400 &&
		httpErr.StatusCode < 500 &&
		httpErr.StatusCode != http.StatusTooManyRequests
}

func (a *App) Run(ctx context.Context) error {
	cfg := a.Config()
	a.Logger.Info("Starting Immich Sync", "dedup_mode", cfg.EffectiveDedupMode())

	id, name, err := a.waitForImmich(ctx)
	if err != nil {
		if ctx.Err() != nil {
			a.Logger.Info("Shutdown requested, stopping sync loop")
			return nil
		}
		return fmt.Errorf("failed to connect to Immich: %w", err)
	}
	a.Logger.Info("Connected to Immich", "user_id", id, "name", name)
	a.logImmichVersion(ctx)
	a.cfgMu.Lock()
	a.ImmichUserID = id
	a.immichUserName = name
	a.cfgMu.Unlock()
	a.applyNotificationTarget(a.Config())
	progress.AddEvent("info", "system", "Connected to Immich", map[string]any{"name": name})
	a.RunPreflight(ctx)

	if len(cfg.GooglePhotos) == 0 {
		a.Logger.Warn("No albums configured; waiting for an album to be added")
	}

	// Description updates are applied asynchronously so a slow metadata
	// extraction job never blocks the upload workers.
	for i := 0; i < 4; i++ {
		go a.descriptionWorker(ctx)
	}
	a.requeuePendingDescriptions()

	// Videos left by a killed run are never picked up again.
	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	spoolDir := filepath.Join(dataDir, "import-staging")
	if err := fsutil.ResetDir(spoolDir, 0755); err != nil {
		a.Logger.Warn("Videos are downloaded into memory because the staging directory is not usable", "error", err)
	} else {
		a.spoolDir = spoolDir
	}

	// Initialize schedule - all albums due immediately
	nextRun := make(map[string]time.Time)
	intervals := scheduleIntervals(cfg.GooglePhotos)
	nowStart := time.Now()
	for _, ac := range cfg.GooglePhotos {
		nextRun[ac.ScheduleKey()] = nowStart
	}
	progress.SetScheduleTimes(time.Time{}, nowStart)
	retries := albumRetries{}

	for {
		// Check for shutdown between cycles
		select {
		case <-ctx.Done():
			a.Logger.Info("Shutdown requested, stopping sync loop")
			return nil
		default:
		}

		cfg = a.Config()
		if cfg == nil {
			cfg = &config.Config{}
		}
		// Pick up albums and intervals saved while the app was running. New
		// albums run immediately; removed albums stop being scheduled.
		currentIntervals := scheduleIntervals(cfg.GooglePhotos)
		for key, interval := range currentIntervals {
			if _, ok := nextRun[key]; !ok {
				nextRun[key] = time.Now()
			}
			if previous, ok := intervals[key]; ok && previous != interval {
				// The interval changed while the app was running. Run the album
				// now and apply the new interval from this completion.
				nextRun[key] = time.Now()
			}
		}
		for key := range nextRun {
			if _, ok := currentIntervals[key]; !ok {
				delete(nextRun, key)
			}
		}
		intervals = currentIntervals
		// Albums a newer preflight run cleared sync now instead of waiting
		// out the interval they were rescheduled to when skipped.
		for _, key := range a.takeUnblocked() {
			if _, ok := nextRun[key]; ok {
				nextRun[key] = time.Now()
			}
		}

		albumWorkers := cfg.AlbumWorkers
		if albumWorkers < 1 {
			albumWorkers = 1
		}

		// Collect albums due for sync and find earliest next run
		var due []config.GooglePhotosConfig
		earliest := time.Now().Add(24 * time.Hour)

		for _, ac := range cfg.GooglePhotos {
			if !time.Now().Before(nextRun[ac.ScheduleKey()]) {
				due = append(due, ac)
			} else if nextRun[ac.ScheduleKey()].Before(earliest) {
				earliest = nextRun[ac.ScheduleKey()]
			}
		}
		a.recheckBlockedAlbums(ctx, due, nextRun)
		due, earliest = a.skipBlockedAlbums(due, nextRun, earliest)

		if len(due) > 0 {
			a.nextSync.Store(nil)
			a.times.reset()
			progress.BeginCycle(len(due))
			a.logImmichVersion(ctx)
			// Fetch album list and global assets from Immich once per sync cycle
			albumCache, albumsErr := a.Client.GetAlbums(ctx)
			if albumsErr != nil {
				a.Logger.Warn("Failed to fetch Immich album list; albums without an Immich album ID are skipped this cycle so no duplicate album is created", "error", albumsErr)
			}

			globalAssets, err := a.Client.SearchAssets(ctx, "gphotos2immich-go")
			if err != nil {
				a.Logger.Warn("Failed to fetch global assets, dedup state will be trusted without verification", "error", err)
				globalAssets = nil
			} else {
				a.Logger.Debug("Pre-fetched global assets from Immich", "count", globalAssets.Count)
				if stateCount := a.State.Count(); stateCount > 0 && globalAssets.Count*2 < stateCount {
					a.Logger.Warn("Global asset search returned far fewer assets than the local dedup state; some state entries may look missing",
						"state_entries", stateCount, "global_assets", globalAssets.Count)
				}
			}

			a.Logger.Info("Processing due albums", "count", len(due), "album_workers", albumWorkers)

			cycle := newCycle(a, albumCache, albumsErr, globalAssets)

			// Process due albums concurrently with bounded concurrency
			sem := make(chan struct{}, albumWorkers)
			var wg sync.WaitGroup
			resultsCh := make(chan albumRunResult, len(due))
			for _, ac := range due {
				wg.Add(1)
				go func(ac config.GooglePhotosConfig) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					result := a.processAlbum(ctx, ac, cycle)
					result.Account = a.accountLabel(ac)
					result.Key = ac.ScheduleKey()
					resultsCh <- result
				}(ac)
			}
			wg.Wait()
			close(resultsCh)

			var added, skipped, failed int
			var failedAlbums []string
			var results []albumRunResult
			failedKeys := make(map[string]bool)
			for result := range resultsCh {
				if result.Err != nil {
					failedKeys[result.Key] = true
				}
				results = append(results, result)
				added += result.Added
				skipped += result.Skipped
				failed += result.Failed
				if result.Err != nil {
					failedAlbums = append(failedAlbums, fmt.Sprintf("%s: %v", result.Album, result.Err))
				}
			}
			a.logCycleTotals(results)
			a.reportTimes()
			// A cycle cut short by a shutdown is not a failure to report.
			if a.Notifier != nil && ctx.Err() == nil {
				if len(failedAlbums) > 0 || failed > 0 {
					description := fmt.Sprintf("%d added, %d skipped, %d failed.", added, skipped, failed)
					if len(failedAlbums) > 0 {
						shown := failedAlbums
						if len(shown) > 3 {
							shown = shown[:3]
						}
						description += " " + strings.Join(shown, "; ")
					}
					if a.failuresAreNews(results) && a.Notifier.Send(ctx, notify.EventSyncFailed, "error",
						"gPhotos2Immich sync failed", description,
						map[string]any{"added": added, "skipped": skipped, "failed": failed}) {
						a.recordFailures(results)
					}
				} else if added > 0 {
					a.Notifier.Send(ctx, notify.EventImportComplete, "success",
						"gPhotos2Immich import complete",
						fmt.Sprintf("Added %d photos from %d albums.", added, len(due)),
						map[string]any{"added": added, "albums": len(due)})
				}
			}
			a.clearRecovered(results)
			progress.FinishCycle(added, skipped, failed)
			if err := a.pending.save(); err != nil {
				a.Logger.Warn("Could not save queued description updates", "error", err)
			}

			// Schedule next runs and record completion
			a.enqueueDescriptions(a.pending.takeFailed())
			nowCompleted := time.Now()
			nextEarliest := nowCompleted.Add(24 * time.Hour)
			for _, ac := range due {
				delete(nextRun, ac.ScheduleKey())
			}
			retries.update(due, failedKeys)
			for _, ac := range due {
				next := nowCompleted.Add(retries.delay(ac))
				// Entries that share a link run together, at the shortest
				// interval among them.
				if other, ok := nextRun[ac.ScheduleKey()]; ok && other.Before(next) {
					next = other
				}
				nextRun[ac.ScheduleKey()] = next
				a.Logger.Info("Scheduled next sync", "account", a.accountLabel(ac), "album", redact.AlbumLabel(ac.AlbumName, ac.ScheduleKey()), "next_run", logfmt.Timestamp(nextRun[ac.ScheduleKey()]))
			}
			for _, nr := range nextRun {
				if nr.Before(nextEarliest) {
					nextEarliest = nr
				}
			}
			progress.SetScheduleTimes(nowCompleted, nextEarliest)
			continue
		}

		// Wait until the next album is due or context cancellation
		waitDuration := time.Until(earliest)
		if waitDuration < time.Second {
			waitDuration = time.Second
		}
		// Not `earliest`: that is capped at 24h to bound the wait.
		next := earliestRun(nextRun)
		a.nextSync.Store(&next)
		a.Logger.Debug("Waiting for next sync cycle", "wait", waitDuration.Round(time.Second))

		select {
		case <-ctx.Done():
			a.Logger.Info("Shutdown requested, stopping sync loop")
			return nil
		case <-a.configCh:
			a.Logger.Debug("Configuration changed, refreshing schedule")
			continue
		case <-a.syncCh:
			a.Logger.Info("Sync triggered manually, running all albums immediately")
			progress.AddEvent("info", "system", "Sync triggered manually", nil)
			now := time.Now()
			if latest := a.Config(); latest != nil {
				for _, ac := range latest.GooglePhotos {
					nextRun[ac.ScheduleKey()] = now
				}
			}
		case <-time.After(waitDuration):
		}
	}
}

// scheduleIntervals returns the sync interval of every schedule key. Entries may
// share a link (one album imported for two Immich users); their intervals are
// joined, so differing ones are a stable value. Comparing them one by one
// looked like a change on every pass and synced the album in an endless loop.
func scheduleIntervals(albums []config.GooglePhotosConfig) map[string]string {
	intervals := make(map[string]string, len(albums))
	for _, ac := range albums {
		key := ac.ScheduleKey()
		if existing, ok := intervals[key]; ok {
			intervals[key] = existing + "|" + ac.SyncInterval
			continue
		}
		intervals[key] = ac.SyncInterval
	}
	return intervals
}

type processResult struct {
	ID              string
	WasUploaded     bool
	Error           error
	BytesDownloaded int64
	BytesUploaded   int64
}

// immichClientFor returns the Immich client that imports this album. An album
// can name an AccountMapping whose API key belongs to another Immich user, so
// the assets land in that user's library (Option A). Unknown or keyless
// mappings fall back to the primary client.
func (a *App) immichClientFor(ac config.GooglePhotosConfig) *immich.Client {
	cfg := a.Config()
	if cfg == nil || a.Client == nil {
		return a.Client
	}
	wanted := strings.TrimSpace(ac.ImmichAccountID)
	if wanted == "" {
		return a.Client
	}
	for _, acc := range cfg.Accounts {
		if !strings.EqualFold(strings.TrimSpace(acc.ID), wanted) &&
			!strings.EqualFold(strings.TrimSpace(acc.ImmichUserID), wanted) {
			continue
		}
		key := strings.TrimSpace(acc.ImmichAPIKey)
		if key == "" {
			return a.Client
		}
		workers := cfg.Workers
		if workers < 1 {
			workers = 1
		}
		return immich.NewClient(cfg.ApiURL, key, workers)
	}
	return a.Client
}

// resolveAlbumID finds or creates the Immich album for a config entry in the
// album's own account. It never creates an album when the account's album
// list could not be read, because the album may well exist: creating it again
// on every failed cycle is how duplicate albums pile up. Finding and creating
// one name is serialized, so two entries with the same title share one album.
func (a *App) resolveAlbumID(ctx context.Context, ac config.GooglePhotosConfig, albumTitle string, cycle *syncCycle, scope accountScope, logger *slog.Logger) (string, error) {
	if ac.ImmichAlbumID != "" {
		return ac.ImmichAlbumID, nil
	}
	unlock := cycle.lockTitle(scope, albumTitle)
	defer unlock()

	albums, err := cycle.albumsFor(ctx, scope)
	if err != nil {
		return "", fmt.Errorf("could not read the Immich album list, so album %q is not created now to avoid a duplicate: %w", albumTitle, err)
	}
	binding := albumBindingKey(ac, scope)
	remember := func(id string) string {
		if binding != "" && a.State != nil {
			a.State.Set(binding, id)
		}
		return id
	}
	if binding != "" && a.State != nil {
		if bound, ok := a.State.Get(binding); ok {
			for _, album := range albums {
				if album.Id == bound {
					return bound, nil
				}
			}
		}
	}
	wanted := strings.TrimSpace(albumTitle)
	for _, album := range albums {
		if !strings.EqualFold(strings.TrimSpace(album.AlbumName), wanted) {
			continue
		}
		own, err := a.ownsAlbum(ctx, scope, album)
		if err != nil {
			return "", fmt.Errorf("could not check who owns the Immich album %q: %w", albumTitle, err)
		}
		if own {
			return remember(album.Id), nil
		}
		logger.Info("Another user shares an album with this name; it is not used. To import into it, choose it for this album", "title", albumTitle)
	}
	logger.Info("Creating Immich album", "title", albumTitle)
	newAlbum, err := scope.client.CreateAlbum(ctx, albumTitle)
	if err != nil {
		return "", fmt.Errorf("create Immich album %q: %w", albumTitle, err)
	}
	cycle.rememberAlbum(scope, *newAlbum)
	return remember(newAlbum.Id), nil
}

// ownsAlbum reports whether an album belongs to the user of the scope's key.
// Finding another user's shared album by its name put the photos in there.
func (a *App) ownsAlbum(ctx context.Context, scope accountScope, album immich.Album) (bool, error) {
	owner := album.Owner()
	if owner == "" {
		return true, nil // older versions only list the user's own albums
	}
	if scope.namespace == "" {
		a.cfgMu.RLock()
		id := a.ImmichUserID
		a.cfgMu.RUnlock()
		if id != "" {
			return owner == id, nil
		}
	}
	id, _, err := scope.client.GetUser(ctx)
	return owner == id, err
}

// albumBindingKey is the dedup-state key that holds the Immich album of a config
// entry. After the first sync the album is found by ID: matching by name alone
// made a second album, with every photo in it, as soon as the album was renamed
// in Google or in Immich. The configured name is part of the key, so changing it
// there still selects another album.
func albumBindingKey(ac config.GooglePhotosConfig, scope accountScope) string {
	key := ac.ScheduleKey()
	if key == "" {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(ac.AlbumName))
	return scope.namespace + "album:" + redact.Ref(key+"\x00"+name)
}

// checkImportOwner refuses an album whose immichAccountId names no known
// account, for example after the account was deleted. The main connection would
// import it into another person's library.
func (a *App) checkImportOwner(ac config.GooglePhotosConfig) error {
	wanted := strings.TrimSpace(ac.ImmichAccountID)
	cfg := a.Config()
	if wanted == "" || cfg == nil {
		return nil
	}
	a.cfgMu.RLock()
	main := a.ImmichUserID
	a.cfgMu.RUnlock()
	if strings.EqualFold(wanted, main) {
		return nil
	}
	for _, acc := range cfg.Accounts {
		if strings.EqualFold(strings.TrimSpace(acc.ID), wanted) || strings.EqualFold(strings.TrimSpace(acc.ImmichUserID), wanted) {
			return nil
		}
	}
	return errors.New("the Immich account this album is imported for no longer exists; choose another import owner")
}

// prefetchAlbumAssets fetches existing assets from an Immich album for deduplication.
func (a *App) prefetchAlbumAssets(ctx context.Context, albumId string, logger *slog.Logger, client *immich.Client) *immich.AssetIndex {
	index := immich.NewAssetIndex()
	if albumId == "" {
		return index
	}
	albumDetails, err := client.GetAlbum(ctx, albumId)
	if err != nil {
		logger.Warn("Failed to fetch album details", "error", err)
		return index
	}
	for _, asset := range albumDetails.Assets {
		index.Add(asset.Id, asset.OriginalFileName, "", "")
		if asset.ShownAt != "" {
			index.ShownAt[asset.Id] = asset.ShownAt
		}
	}
	logger.Debug("Pre-fetched album assets", "count", index.Count)
	return index
}

type albumRunResult struct {
	Album   string
	Account string // log label of the Immich account that imported the album
	Key     string // schedule key
	Added   int
	Skipped int
	Failed  int
	Err     error
}

// scrapeAlbum reads a public shared album. Tests replace it.
var scrapeAlbum = googlephotos.ScrapeAlbum

func (a *App) processAlbum(ctx context.Context, ac config.GooglePhotosConfig, cycle *syncCycle) albumRunResult {
	cfg := a.Config()
	if cfg == nil {
		cfg = &config.Config{}
	}
	if err := a.checkImportOwner(ac); err != nil {
		label := redact.AlbumLabel(ac.AlbumName, ac.ScheduleKey())
		a.Logger.Error("Album is not imported", "album", label, "error", err)
		progress.FailAlbum(label, err)
		return albumRunResult{Album: label, Err: err}
	}
	if ac.IsPrivate() {
		return a.processPrivateAlbum(ctx, ac, cycle)
	}
	logger := a.Logger.With("account", a.accountLabel(ac), "album_ref", redact.Ref(ac.URL))
	logger.Info("Syncing Google Photos Album")

	album, err := scrapeAlbum(ctx, a.GPClient, ac.URL)
	if err != nil {
		logger.Error("Error scraping album", "error", err)
		label := redact.AlbumLabel(ac.AlbumName, ac.URL)
		progress.FailAlbum(label, err)
		return albumRunResult{Album: label, Err: err}
	}

	albumTitle := album.Title
	if ac.AlbumName != "" {
		albumTitle = ac.AlbumName
	}
	logger.Info("Found photos in album", "count", len(album.Photos), "title", albumTitle)
	if album.Incomplete != nil {
		logger.Warn("Only part of the album could be read; the items found are synced and the album is reported as failed", "error", album.Incomplete)
	}

	if album.Unreadable > 0 {
		logger.Warn("Some album items could not be read and are not synced", "items", album.Unreadable)
		progress.AddEvent("warning", "album", "Some items could not be read", map[string]any{"album": albumTitle, "items": album.Unreadable})
	}

	if len(album.Photos) == 0 {
		logger.Info("No photos found, skipping")
		if album.Incomplete != nil {
			progress.FailAlbum(albumTitle, album.Incomplete)
			return albumRunResult{Album: albumTitle, Err: album.Incomplete}
		}
		progress.FinishAlbum(albumTitle, 0, 0, 0)
		return albumRunResult{Album: albumTitle}
	}

	// Every Immich call for this album uses the album's own account: the
	// assets must land in that user's library and album.
	scope := a.scopeFor(ac)
	albumClient := scope.client
	albumId, err := a.resolveAlbumID(ctx, ac, albumTitle, cycle, scope, logger)
	if err != nil {
		// Nothing is uploaded without a target album: the next cycle retries
		// the whole album once Immich answers again.
		logger.Error("Could not resolve the Immich album", "error", err)
		progress.FailAlbum(albumTitle, err)
		return albumRunResult{Album: albumTitle, Err: err}
	}
	existingFiles := a.prefetchAlbumAssets(ctx, albumId, logger, albumClient)
	globalAssets := cycle.assetsFor(ctx, scope, logger)

	globalCount := 0
	if globalAssets != nil {
		globalCount = globalAssets.Count
	}
	logger.Debug("Dedup cache loaded", "album_assets", existingFiles.Count, "global_assets", globalCount)

	var newAssetIds []string

	total := len(album.Photos)
	processed := 0
	added := 0
	skipped := 0
	failed := 0
	progress.StartAlbum(albumTitle, total)

	numWorkers := cfg.Workers
	if numWorkers < 1 {
		numWorkers = 1
	}
	if numWorkers > total {
		numWorkers = total
	}

	logger.Debug("Processing items", "total_items", total, "workers", numWorkers)

	// Create and start progress tracker
	tracker := progress.New(albumTitle, total, cfg.Debug)
	tracker.SetAccount(a.accountLabel(ac))
	tracker.Start()

	jobs := make(chan googlephotos.Photo, numWorkers*2)
	results := make(chan processResult, numWorkers*2)
	var wg sync.WaitGroup

	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				id, uploaded, bytesDown, bytesUp, err := a.processItemSafely(ctx, logger, cfg, scope, ac.ImmichAccountID, p, albumTitle, ac.URL, existingFiles, globalAssets)
				results <- processResult{ID: id, WasUploaded: uploaded, Error: err, BytesDownloaded: bytesDown, BytesUploaded: bytesUp}
			}
		}()
	}

	// Feed jobs with context cancellation support
	go func() {
		defer close(jobs)
		for _, p := range album.Photos {
			select {
			case <-ctx.Done():
				return
			case jobs <- p:
			}
		}
	}()

	// Close results after all workers finish
	go func() {
		wg.Wait()
		close(results)
	}()

	// Stream results, flushing new assets to album every 10%
	flushInterval := total / 10
	if flushInterval < 1 {
		flushInterval = 1
	}
	lastFlushCount := 0
	uploadedIDs := make(map[string]bool)
	// addErr is the last failure to put items into the album. A failed batch
	// stays unflushed, so the next flush sends it again.
	var addErr error
	flush := func(ctx context.Context) {
		batch := newAssetIds[lastFlushCount:]
		if albumId == "" || len(batch) == 0 {
			return
		}
		logger.Debug("Adding assets to album", "count", len(batch), "progress", fmt.Sprintf("%d/%d", processed, total))
		addErr = albumAddError(albumClient.AddAssetsToAlbum(ctx, albumId, batch), uploadedIDs, logger)
		if addErr != nil {
			logger.Error("Error adding assets to album", "error", addErr)
			return
		}
		lastFlushCount = len(newAssetIds)
	}

	for res := range results {
		processed++
		wasFailed := false
		wasSkipped := false
		wasAdded := false

		if res.Error != nil {
			logger.Error("Failed to process item", "error", res.Error)
			failed++
			wasFailed = true
		} else {
			if res.WasUploaded {
				added++
				wasAdded = true
			} else {
				skipped++
				wasSkipped = true
			}
			if res.ID != "" {
				newAssetIds = append(newAssetIds, res.ID)
				if res.WasUploaded {
					uploadedIDs[res.ID] = true
				}
			}
		}

		// Update progress tracker
		tracker.RecordItem(res.BytesDownloaded, res.BytesUploaded, wasAdded, wasSkipped, wasFailed)
		progress.RecordImport(albumTitle, wasAdded, wasSkipped, wasFailed)

		// Flush new assets to album periodically for incremental progress
		if len(newAssetIds) > lastFlushCount && processed%flushInterval == 0 {
			flush(ctx)
			// Persist the dedup entries of this stretch too, so a restart
			// mid-album does not download and upload them again.
			a.saveProgress(logger)
		}

		// Log progress every 100 items in debug mode
		if cfg.Debug && processed%100 == 0 {
			logger.Debug("Progress", "processed", processed, "total", total, "added", added, "skipped", skipped, "failed", failed)
		}
	}

	// Stop tracker and print final summary
	tracker.Stop()

	// Final flush: add remaining unflushed assets to album
	if len(newAssetIds) > lastFlushCount {
		// The sync context may already be cancelled by a shutdown; the add
		// still gets a short window so uploaded assets land in the album.
		addCtx, cancelAdd := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		flush(addCtx)
		cancelAdd()
	}
	if cfg.Debug {
		logger.Info("Sync finished", "added", added, "skipped", skipped, "failed", failed, "total", processed)
	}

	// Persist dedup state to disk after each album
	a.saveProgress(logger)

	runErr := album.Incomplete
	if runErr == nil && addErr != nil {
		runErr = fmt.Errorf("add photos to the Immich album: %w", addErr)
	}
	if runErr != nil {
		progress.FailAlbum(albumTitle, runErr)
		return albumRunResult{Album: albumTitle, Added: added, Skipped: skipped, Failed: failed, Err: runErr}
	}
	progress.FinishAlbum(albumTitle, added, skipped, failed)
	return albumRunResult{Album: albumTitle, Added: added, Skipped: skipped, Failed: failed}
}

// albumAddError reduces an album-add result to what makes a run fail. Immich
// refuses assets that were deleted since they were imported; that is expected
// and only logged. A refused asset that this run uploaded is a failure.
func albumAddError(err error, uploaded map[string]bool, logger *slog.Logger) error {
	var refused *immich.AlbumAddError
	if !errors.As(err, &refused) {
		return err
	}
	lost := make(map[string]string)
	for id, reason := range refused.Failed {
		if uploaded[id] {
			lost[id] = reason
		}
	}
	if gone := len(refused.Failed) - len(lost); gone > 0 {
		logger.Warn("Immich did not add some previously imported assets to the album; they were probably deleted", "count", gone)
	}
	if len(lost) > 0 {
		return &immich.AlbumAddError{Failed: lost}
	}
	return nil
}

// processItemSafely turns a panic while handling one item, for example on
// media with an unexpected structure, into a failed item. Otherwise the process
// dies, restarts, syncs every album at once and hits the same item again.
func (a *App) processItemSafely(ctx context.Context, logger *slog.Logger, cfg *config.Config, scope accountScope, account string, p googlephotos.Photo, albumTitle, albumURL string, albumAssets, globalAssets *immich.AssetIndex) (id string, uploaded bool, down, up int64, err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("Internal error while processing an item", "id", p.ID, "panic", r, "stack", string(debug.Stack()))
			id, uploaded, err = "", false, fmt.Errorf("internal error on item %s: %v", p.ID, r)
		}
	}()
	return a.processItem(ctx, logger, cfg, scope, account, p, albumTitle, albumURL, albumAssets, globalAssets)
}

// maxMotionVideoRetries is how many syncs in a row fail an item because its
// motion video could not be fetched, before the still is imported alone.
const maxMotionVideoRetries = 3

// retryMotionVideo reports whether an item whose motion video could not be
// fetched should fail now and be retried by the next sync. An imported item is
// never downloaded again, so importing the still at once loses the video over
// one bad response. The limit keeps an item with a broken video importable.
func (a *App) retryMotionVideo(key string) bool {
	a.sidecarMu.Lock()
	defer a.sidecarMu.Unlock()
	if a.sidecarMisses == nil {
		a.sidecarMisses = make(map[string]int)
	}
	if a.sidecarMisses[key]++; a.sidecarMisses[key] < maxMotionVideoRetries {
		return true
	}
	delete(a.sidecarMisses, key)
	return false
}

// processItem imports one album item into the album's Immich account. Every
// Immich call goes through scope.client, and the dedup entry is stored under
// scope.namespace, so albums of different Immich users never share entries.
// account is the album's immichAccountId, kept with queued description updates.
func (a *App) processItem(ctx context.Context, logger *slog.Logger, cfg *config.Config, scope accountScope, account string, p googlephotos.Photo, albumTitle, albumURL string, albumAssets, globalAssets *immich.AssetIndex) (string, bool, int64, int64, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	client := scope.client
	if client == nil {
		client = a.Client
	}
	safeId := strings.ReplaceAll(p.ID, "/", "_")
	safeId = strings.ReplaceAll(safeId, ":", "_")
	baseName := fmt.Sprintf("gp_%s", safeId)
	stateKey := scope.namespace + baseName
	isVideoItem := p.IsVideo

	// Album-level dedup: the album is fetched fresh from Immich, so a hit here
	// is authoritative even when the persistent state is stale.
	if assetId, exists := findIndexedAsset(albumAssets, baseName, isVideoItem); exists {
		logger.Debug("Asset already in album (Immich album lookup)", "id", assetId, "filename", baseName)
		a.recoverDescription(account, stateKey, assetId, p, albumTitle, albumURL, globalAssets)
		a.State.Set(stateKey, assetId)
		a.maybeQueueDescription(account, assetId, p, albumTitle, albumURL, globalAssets)
		a.repairTime(ctx, logger, client, account, assetId, p.TakenAt, albumAssets, globalAssets)
		return "", false, 0, 0, nil
	}

	// Global dedup: assets uploaded by this tool, including compressed
	// replacements whose filename carries a ".cmp" marker.
	if assetId, exists := findIndexedAsset(globalAssets, baseName, isVideoItem); exists {
		logger.Debug("Asset exists in Immich (global search), adding to album", "id", assetId, "filename", baseName)
		a.recoverDescription(account, stateKey, assetId, p, albumTitle, albumURL, globalAssets)
		a.State.Set(stateKey, assetId)
		a.maybeQueueDescription(account, assetId, p, albumTitle, albumURL, globalAssets)
		a.repairTime(ctx, logger, client, account, assetId, p.TakenAt, albumAssets, globalAssets)
		return assetId, false, 0, 0, nil
	}

	// The user's own copy of a photo, which has its own file name. It is not in
	// the global index, so below it would count as deleted, and with
	// dedupMode=repair it would be downloaded again by every sync.
	if known, ok := a.State.Get(stateKey); ok && globalAssets != nil && !globalAssets.IDs[known] &&
		albumAssets.HasType(known, isVideoItem) {
		logger.Debug("Asset already in album (persistent dedup cache)", "id", known, "filename", baseName)
		return "", false, 0, 0, nil
	}

	// Persistent local state catches assets uploaded under a different
	// deviceId/filename. Verify it when the global index is available so
	// deletions and compressed replacements are handled correctly.
	stateAssetID, stateAction := a.resolveStateAssetIn(scope.namespace, baseName, isVideoItem, globalAssets)
	switch stateAction {
	case stateUse:
		logger.Debug("Asset found in persistent dedup cache", "id", stateAssetID, "filename", baseName)
		a.maybeQueueDescription(account, stateAssetID, p, albumTitle, albumURL, globalAssets)
		a.repairTime(ctx, logger, client, account, stateAssetID, p.TakenAt, globalAssets)
		return stateAssetID, false, 0, 0, nil
	case stateSkip:
		logger.Debug("State asset no longer exists in Immich, skipping (dedupMode=safe)",
			"id", stateAssetID, "filename", baseName)
		return "", false, 0, 0, nil
	case stateReupload:
		logger.Info("State asset is missing from Immich, re-uploading (dedupMode=repair)",
			"old_id", stateAssetID, "filename", baseName)
	case stateReprocess:
		logger.Info("State asset has a different media type, re-processing",
			"old_id", stateAssetID, "filename", baseName, "is_video", isVideoItem)
	}

	logger.Debug("Asset not found in dedup, will download",
		"baseName", baseName,
		"gp_item_id", p.ID,
	)

	if cfg.StrictMetadata && p.TakenAt.IsZero() {
		logger.Warn("Skipping item with missing metadata date",
			"id", p.ID)
		return "", false, 0, 0, nil
	}

	// Known before the download, which would otherwise repeat on every sync.
	if cfg.SkipVideos && p.IsVideo {
		logger.Debug("Skipping video item", "id", p.ID)
		return "", false, 0, 0, nil
	}

	if stateAction != stateReprocess {
		if assetId := a.existingFile(ctx, logger, client, p.FileHash); assetId != "" {
			logger.Debug("Original file is already in Immich, adding it to the album", "id", assetId, "filename", baseName)
			a.State.Set(stateKey, assetId)
			a.queueUploadDescription(account, assetId, buildDescription(p, albumTitle, albumURL), p.TakenAt, true)
			return assetId, false, 0, 0, nil
		}
	}

	logger.Debug("Downloading item", "id", safeId)
	media, err := googlephotos.DownloadItemMedia(ctx, a.GPClient, p, a.spoolDir)
	if err != nil {
		return "", false, 0, 0, fmt.Errorf("error downloading item: %w", err)
	}
	if media.Path != "" {
		defer os.Remove(media.Path)
	}
	if media.SidecarErr != nil {
		if a.retryMotionVideo(stateKey) {
			return "", false, 0, 0, fmt.Errorf("could not check for a motion video, retrying on the next sync: %w", media.SidecarErr)
		}
		logger.Warn("Motion video still unavailable; importing the still image alone", "id", safeId, "error", media.SidecarErr)
	}
	data, ext, isVideo := media.Data, media.Ext, media.Kind == "video"

	bytesDownloaded := int64(len(data)) + media.Size
	if len(media.VideoData) > 0 {
		bytesDownloaded += int64(len(media.VideoData))
	}

	// If a type-mismatched state entry turns out to match the media we just
	// downloaded (for example a video whose album metadata said image), keep
	// the existing asset instead of re-uploading it on every sync.
	if stateAssetID != "" && globalAssets != nil && globalAssets.IDs[stateAssetID] {
		downloadedIsVideo := media.Kind == "video"
		stateType := globalAssets.Types[stateAssetID]
		if (downloadedIsVideo && stateType == "VIDEO") || (!downloadedIsVideo && stateType == "IMAGE") {
			logger.Debug("Downloaded media matches existing state asset, skipping upload",
				"id", stateAssetID, "filename", baseName)
			a.maybeQueueDescription(account, stateAssetID, p, albumTitle, albumURL, globalAssets)
			return stateAssetID, false, bytesDownloaded, 0, nil
		}
	}

	if isVideo && cfg.SkipVideos {
		logger.Debug("Skipping video item", "id", p.ID)
		return "", false, bytesDownloaded, 0, nil
	}

	filename := baseName + ext
	if isVideo {
		logger.Debug("Classified item as video",
			"id", safeId,
			"filename", filename,
			"ext", ext,
		)
	}

	description := buildDescription(p, albumTitle, albumURL)

	if p.TakenAt.IsZero() {
		logger.Warn("Uploading item with missing metadata date (using current time)",
			"id", safeId, "is_video", isVideo)
	}

	// Handle motion photos for images
	if !isVideo {
		imageData, videoData, isMotion, hadMotionXMP := googlephotos.ExtractMotionPhoto(data, a.Logger)
		motionVideoExt := ".mp4"
		// Some Motion Photos contain identifying XMP metadata while Google
		// serves the video component separately through the =dv endpoint.
		// Preserve upstream's sidecar behavior for those files.
		if !isMotion && hadMotionXMP {
			sidecarData, sidecarExt, sidecarErr := googlephotos.DownloadMotionVideoSidecar(ctx, a.GPClient, p.URL)
			if sidecarErr == nil {
				videoData = sidecarData
				isMotion = true
				if sidecarExt != "" {
					motionVideoExt = sidecarExt
				}
				logger.Debug("Motion photo sidecar downloaded",
					"id", safeId,
					"video_size", len(videoData),
				)
			} else if !errors.Is(sidecarErr, googlephotos.ErrNoSidecar) && a.retryMotionVideo(stateKey) {
				return "", false, bytesDownloaded, 0, fmt.Errorf("could not fetch the motion video, retrying on the next sync: %w", sidecarErr)
			} else {
				logger.Debug("Motion XMP found but sidecar unavailable, stripping XMP flags",
					"id", safeId,
					"error", sidecarErr,
				)
				googlephotos.StripMotionPhotoXMP(imageData)
			}
		}

		// Live photos detected via Apple QuickTime sidecar metadata: the
		// video component was already fetched by DownloadItemMedia.
		if !isMotion && !hadMotionXMP && media.Kind == "live" {
			videoData = media.VideoData
			isMotion = true
			if media.VideoExt != "" {
				motionVideoExt = media.VideoExt
			}
			logger.Debug("Live photo sidecar downloaded",
				"id", safeId,
				"video_size", len(videoData),
			)
		}

		if isMotion {
			logger.Debug("Detected motion photo",
				"id", safeId,
				"image_size", len(imageData),
				"video_size", len(videoData),
			)

			// Upload the video part first
			videoFilename := baseName + motionVideoExt
			videoId, videoDup, videoErr := client.UploadAssetWithVisibility(ctx,
				videoData, videoFilename, p.TakenAt, "", "hidden")
			if videoErr != nil && (!immich.IsRejected(videoErr) || immich.IsUnserved(videoErr)) {
				// Nothing was recorded, so the next sync retries the pair.
				return "", false, bytesDownloaded, 0, fmt.Errorf("error uploading motion video %s: %w", videoFilename, videoErr)
			}
			if videoErr != nil {
				logger.Warn("Failed to upload motion video, uploading image as static photo", "error", videoErr)
			} else if videoDup {
				logger.Debug("Motion video deduplicated by Immich", "filename", videoFilename, "id", videoId)
			}

			// Upload the image linked to the video
			var uploadedId string
			var isDup bool
			if videoId != "" {
				uploadedId, isDup, err = client.UploadAssetWithLive(ctx,
					imageData, filename, p.TakenAt, description, videoId)
			} else {
				uploadedId, isDup, err = client.UploadAsset(ctx,
					imageData, filename, p.TakenAt, description)
			}
			if err != nil {
				return "", false, bytesDownloaded, 0, fmt.Errorf("error uploading %s: %w", filename, err)
			}
			if uploadedId == "" {
				return "", false, bytesDownloaded, 0, fmt.Errorf("upload returned empty ID for %s", filename)
			}
			// Only apply the live photo link for deduplicated assets, since UploadAssetWithLive
			// already applied it during the initial upload
			if videoId != "" && isDup {
				if linkErr := client.LinkLivePhotoToAsset(ctx, uploadedId, videoId); linkErr != nil {
					if isPermissionError(linkErr) {
						logger.Warn("Immich API key is missing the asset.update permission; live-photo link was not applied",
							"photo_id", uploadedId, "video_id", videoId, "error", linkErr)
					} else {
						logger.Warn("Failed to link motion video to deduplicated photo", "photo_id", uploadedId, "video_id", videoId, "error", linkErr)
					}
				}
			}

			bytesUploaded := int64(len(imageData))
			if videoId != "" {
				bytesUploaded += int64(len(videoData))
			}
			a.State.Set(stateKey, uploadedId)
			a.queueUploadDescription(account, uploadedId, description, p.TakenAt, isDup)
			if isDup {
				logger.Debug("Motion photo deduplicated by Immich", "filename", filename, "id", uploadedId)
				return uploadedId, false, bytesDownloaded, bytesUploaded, nil
			}
			logger.Debug("Uploaded motion photo", "filename", filename, "id", uploadedId)
			return uploadedId, true, bytesDownloaded, bytesUploaded, nil
		}

		// Not a motion photo
		data = imageData
	}

	var uploadedId string
	var isDup bool
	if media.Path != "" {
		uploadedId, isDup, err = client.UploadAssetFromFile(ctx, media.Path, filename, p.TakenAt, description)
	} else {
		uploadedId, isDup, err = client.UploadAsset(ctx, data, filename, p.TakenAt, description)
	}
	if err != nil {
		return "", false, bytesDownloaded, 0, fmt.Errorf("error uploading %s: %w", filename, err)
	}
	if uploadedId == "" {
		return "", false, bytesDownloaded, 0, fmt.Errorf("upload returned empty ID for %s", filename)
	}

	bytesUploaded := int64(len(data)) + media.Size
	a.State.Set(stateKey, uploadedId)
	a.queueUploadDescription(account, uploadedId, description, p.TakenAt, isDup)

	if isDup {
		logger.Debug("Asset deduplicated by Immich", "filename", filename, "id", uploadedId)
		return uploadedId, false, bytesDownloaded, bytesUploaded, nil
	}

	logger.Debug("Uploaded item", "filename", filename, "id", uploadedId)
	return uploadedId, true, bytesDownloaded, bytesUploaded, nil
}

func findIndexedAsset(index *immich.AssetIndex, baseName string, isVideo bool) (string, bool) {
	if index == nil {
		return "", false
	}
	if isVideo {
		return index.FindVideo(baseName, "")
	}
	return index.FindImage(baseName)
}

type stateAction int

const (
	stateNone stateAction = iota
	stateUse
	stateSkip
	stateReupload
	stateReprocess
)

// resolveStateAsset decides what to do with a persistent state entry for an
// item. It returns the asset ID and one of:
//   - stateNone: no state entry, continue with a normal download.
//   - stateUse: the entry is still valid (or a replacement was adopted).
//   - stateSkip: the asset was deleted and safe mode says to respect that.
//   - stateReupload: the asset is missing and repair mode wants it back.
func (a *App) resolveStateAsset(baseName string, isVideo bool, globalAssets *immich.AssetIndex) (string, stateAction) {
	return a.resolveStateAssetIn("", baseName, isVideo, globalAssets)
}

// resolveStateAssetIn is resolveStateAsset for the dedup entries of one
// account namespace ("" for the primary account).
func (a *App) resolveStateAssetIn(namespace, baseName string, isVideo bool, globalAssets *immich.AssetIndex) (string, stateAction) {
	assetID, exists := a.State.Get(namespace + baseName)
	if !exists {
		return "", stateNone
	}

	cfg := a.Config()
	if cfg == nil {
		cfg = &config.Config{}
	}
	if !cfg.VerifyDedupState() || globalAssets == nil {
		return assetID, stateUse
	}

	if globalAssets.IDs[assetID] {
		stateType := globalAssets.Types[assetID]
		if (isVideo && stateType == "VIDEO") || (!isVideo && stateType == "IMAGE") {
			return assetID, stateUse
		}
		// The state points at a different media type. This is the old HEIC
		// Live Photo bug (an image item recorded as its .mov clip), so
		// re-process the item instead of skipping it. Keep the ID so the
		// post-download check can still avoid a needless re-upload when the
		// downloaded media actually matches the existing asset.
		return assetID, stateReprocess
	}

	if cfg.AdoptReplacements() {
		if replacement, ok := globalAssets.FindReplacement(baseName, isVideo); ok {
			a.State.Set(namespace+baseName, replacement)
			return replacement, stateUse
		}
	}

	// An incomplete index does not prove that the asset was deleted.
	if globalAssets.Truncated {
		return assetID, stateUse
	}
	if cfg.ReuploadMissing() {
		return "", stateReupload
	}
	return "", stateSkip
}
