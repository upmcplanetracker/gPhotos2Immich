package app

import (
	"context"
	"fmt"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/logfmt"
	"warreth.dev/gphotos2immich/pkg/preflight"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/redact"
)

const (
	// preflightDebounce delays the re-check after a config change, so a burst
	// of Web UI autosaves runs the checks once.
	preflightDebounce = 5 * time.Second
	// preflightRunTimeout bounds a background re-check.
	preflightRunTimeout = 5 * time.Minute
	// preflightMaxAge is how old a report may be to keep an album blocked.
	preflightMaxAge = time.Minute
)

// RunPreflight checks every credential and endpoint the current
// configuration uses, stores the report for the sync loop and the Web UI,
// and returns it. Runs are serialized. Albums that a previous report blocked
// and this one clears are queued to sync right away.
func (a *App) RunPreflight(ctx context.Context) *preflight.Report {
	if a == nil {
		return nil
	}
	a.preflightRunMu.Lock()
	defer a.preflightRunMu.Unlock()

	report := a.newPreflightRunner(a.Config()).Run(ctx)

	a.preflightMu.Lock()
	cleared := 0
	for _, key := range a.preflightReport.BlockedKeys() {
		if _, still := report.Blocked(key); !still {
			if a.unblocked == nil {
				a.unblocked = make(map[string]bool)
			}
			a.unblocked[key] = true
			cleared++
		}
	}
	a.preflightReport = report
	a.preflightMu.Unlock()

	recordPreflightEvent(report)
	if cleared > 0 {
		a.Logger.Info("Preflight cleared albums; syncing them now", "albums", cleared)
		a.wakeSyncLoop()
	}
	return report
}

// Preflight returns the latest report, or nil before the first run.
func (a *App) Preflight() *preflight.Report {
	if a == nil {
		return nil
	}
	a.preflightMu.Lock()
	defer a.preflightMu.Unlock()
	return a.preflightReport
}

// newPreflightRunner builds the runner for cfg. Tests replace
// preflightRunnerFactory to use fake probes.
func (a *App) newPreflightRunner(cfg *config.Config) *preflight.Runner {
	if a.preflightRunnerFactory != nil {
		return a.preflightRunnerFactory(cfg)
	}
	return &preflight.Runner{Cfg: cfg, Logger: a.Logger}
}

// schedulePreflight re-runs the checks shortly after a config change. It
// does nothing until the first run, so an app that never started syncing
// makes no network calls.
func (a *App) schedulePreflight() {
	a.preflightMu.Lock()
	defer a.preflightMu.Unlock()
	if a.preflightReport == nil {
		return
	}
	if a.preflightTimer != nil {
		a.preflightTimer.Stop()
	}
	a.preflightTimer = time.AfterFunc(preflightDebounce, func() {
		ctx, cancel := context.WithTimeout(context.Background(), preflightRunTimeout)
		defer cancel()
		a.RunPreflight(ctx)
	})
}

// takeUnblocked returns and clears the schedule keys of albums that the
// latest preflight run cleared.
func (a *App) takeUnblocked() []string {
	a.preflightMu.Lock()
	defer a.preflightMu.Unlock()
	if len(a.unblocked) == 0 {
		return nil
	}
	keys := make([]string, 0, len(a.unblocked))
	for key := range a.unblocked {
		keys = append(keys, key)
	}
	a.unblocked = nil
	return keys
}

// wakeSyncLoop makes a waiting sync loop re-read its schedule.
func (a *App) wakeSyncLoop() {
	select {
	case a.configCh <- struct{}{}:
	default:
	}
}

// recheckBlockedAlbums runs the checks again when a due album is blocked by an
// old report. Reports are otherwise refreshed only at startup and on config
// changes, so an album stayed blocked after its cookies were renewed or its
// link worked again. Albums this clears that are not due are made due.
func (a *App) recheckBlockedAlbums(ctx context.Context, due []config.GooglePhotosConfig, nextRun map[string]time.Time) {
	report := a.Preflight()
	if report == nil || time.Since(report.FinishedAt) < preflightMaxAge {
		return
	}
	for _, ac := range due {
		if _, blocked := report.Blocked(ac.ScheduleKey()); blocked {
			a.Logger.Info("Repeating the preflight checks for a blocked album")
			a.RunPreflight(ctx)
			dueKeys := make(map[string]bool, len(due))
			for _, d := range due {
				dueKeys[d.ScheduleKey()] = true
			}
			for _, key := range a.takeUnblocked() {
				// A due album runs in this cycle; it must not run twice.
				if _, ok := nextRun[key]; ok && !dueKeys[key] {
					nextRun[key] = time.Now()
				}
			}
			return
		}
	}
}

// skipBlockedAlbums removes the albums the latest preflight report blocks
// from due. Each skipped album is logged, shown on the Activity page and
// scheduled for its next interval. It returns the albums to run and the
// updated earliest next run.
func (a *App) skipBlockedAlbums(due []config.GooglePhotosConfig, nextRun map[string]time.Time, earliest time.Time) ([]config.GooglePhotosConfig, time.Time) {
	report := a.Preflight()
	if report == nil {
		return due, earliest
	}
	runnable := make([]config.GooglePhotosConfig, 0, len(due))
	now := time.Now()
	for _, ac := range due {
		reason, blocked := report.Blocked(ac.ScheduleKey())
		if !blocked {
			runnable = append(runnable, ac)
			continue
		}
		label := redact.AlbumLabel(ac.AlbumName, ac.ScheduleKey())
		next := now.Add(albumInterval(ac))
		nextRun[ac.ScheduleKey()] = next
		if next.Before(earliest) {
			earliest = next
		}
		a.Logger.Warn("Skipping album until its preflight check passes", "account", a.accountLabel(ac), "album", label,
			"reason", reason, "next_run", logfmt.Timestamp(next))
		progress.AddEvent("warning", "album", "Skipped "+label, map[string]any{"reason": reason})
	}
	return runnable, earliest
}

// albumInterval parses an album's sync interval, defaulting to 24 hours.
func albumInterval(ac config.GooglePhotosConfig) time.Duration {
	interval, err := time.ParseDuration(ac.SyncInterval)
	if err != nil || interval <= 0 {
		return 24 * time.Hour
	}
	return interval
}

// recordPreflightEvent adds a summary of the report to the Activity page.
func recordPreflightEvent(report *preflight.Report) {
	fields := map[string]any{"ok": report.OK, "warnings": report.Warn, "failed": report.Fail}
	switch report.Status {
	case preflight.StatusFail:
		progress.AddEvent("error", "system", fmt.Sprintf("Preflight: %d check(s) failed", report.Fail), fields)
	case preflight.StatusWarn:
		progress.AddEvent("warning", "system", fmt.Sprintf("Preflight: %d warning(s)", report.Warn), fields)
	default:
		progress.AddEvent("success", "system", "Preflight: all checks passed", fields)
	}
}
