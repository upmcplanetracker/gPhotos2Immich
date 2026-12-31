package app

import (
	"context"
	"time"

	"warreth.dev/gphotos2immich/pkg/notify"
	"warreth.dev/gphotos2immich/pkg/preflight"
	"warreth.dev/gphotos2immich/pkg/progress"
)

const (
	// sessionCheckEvery is how often the saved Google sessions are tried.
	sessionCheckEvery = 6 * time.Hour
	// sessionConfirmAfter is the wait before a refused session is tried again. A
	// single odd answer from Google is not worth an alert.
	sessionConfirmAfter = time.Minute
	// sessionRemindEvery is how often a session that stays expired is reported.
	sessionRemindEvery = 7 * 24 * time.Hour
)

// watchSessions tries the saved Google browser sessions a minute after the start
// and then every few hours, and sends an alert when one has expired. Without it,
// an expired session only shows when an album that needs it fails. It makes no
// requests while nobody asked for the alert.
func (a *App) watchSessions(ctx context.Context) {
	reported := make(map[string]time.Time)
	timer := time.NewTimer(sessionConfirmAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		a.checkSessions(ctx, reported, sessionConfirmAfter)
		timer.Reset(sessionCheckEvery)
	}
}

// checkSessions reports every session that Google refuses twice, confirm apart.
// reported holds when each one was last reported; a session that works again is
// taken out of it.
func (a *App) checkSessions(ctx context.Context, reported map[string]time.Time, confirm time.Duration) {
	if !a.Notifier.Enabled(notify.EventSessionExpired) {
		return
	}
	due := func() []preflight.Check {
		var expired []preflight.Check
		for _, check := range a.newPreflightRunner(a.Config()).CheckSessions(ctx) {
			switch last, ok := reported[check.Target]; {
			case check.Status == preflight.StatusOK:
				delete(reported, check.Target)
			case check.Expired && (!ok || time.Since(last) >= sessionRemindEvery):
				expired = append(expired, check)
			}
		}
		return expired
	}
	if len(due()) == 0 {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(confirm):
	}
	for _, check := range due() {
		a.Logger.Warn("Google session expired", "account", check.Target)
		progress.AddEvent("error", "system", "Google session expired", map[string]any{"account": check.Target})
		if a.Notifier.Send(ctx, notify.EventSessionExpired, "error", "Google session expired",
			"Google no longer accepts the saved cookies of "+check.Target+
				". Export cookies.txt again and save it under Accounts & Users. Albums with a share link keep syncing.",
			map[string]any{"account": check.Target}) {
			reported[check.Target] = time.Now()
		}
	}
}
