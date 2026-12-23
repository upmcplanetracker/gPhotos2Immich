package app

import (
	"fmt"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
)

// retryDelays are the waits before an album that failed runs again. Without them
// one short outage, such as the network coming up after Immich at boot, cost a
// whole sync interval. After the last one the album is back on its interval
// until it has worked once, so a dead link is not retried forever.
var retryDelays = []time.Duration{15 * time.Minute, time.Hour, 4 * time.Hour}

// albumRetries counts, per schedule key, how often in a row an album failed.
type albumRetries map[string]int

// update counts the result of one cycle. Entries that share a link count once.
func (r albumRetries) update(due []config.GooglePhotosConfig, failed map[string]bool) {
	counted := make(map[string]bool, len(due))
	for _, ac := range due {
		key := ac.ScheduleKey()
		if counted[key] {
			continue
		}
		counted[key] = true
		if failed[key] {
			r[key]++
		} else {
			delete(r, key)
		}
	}
}

// delay returns the wait until the next run: the album's interval, or a shorter
// retry delay after a failure.
func (r albumRetries) delay(ac config.GooglePhotosConfig) time.Duration {
	interval := albumInterval(ac)
	if n := r[ac.ScheduleKey()]; n > 0 && n <= len(retryDelays) {
		return min(retryDelays[n-1], interval)
	}
	return interval
}

// failureText is what identifies the failure of one album run, or "".
func (r albumRunResult) failureText() string {
	switch {
	case r.Err != nil:
		return r.Err.Error()
	case r.Failed > 0:
		return "items failed"
	}
	return ""
}

func (r albumRunResult) failureSource() string { return fmt.Sprintf("%s\x00%s", r.Key, r.Account) }

// failuresAreNews reports whether any failure of this cycle was not notified in
// the last day. Retries and short intervals would repeat the same message.
func (a *App) failuresAreNews(results []albumRunResult) bool {
	for _, result := range results {
		if text := result.failureText(); text != "" && a.reported.Due(result.failureSource(), text) {
			return true
		}
	}
	return false
}

// recordFailures remembers the failures of a delivered notification.
func (a *App) recordFailures(results []albumRunResult) {
	for _, result := range results {
		if text := result.failureText(); text != "" {
			a.reported.Sent(result.failureSource(), text)
		}
	}
}

// clearRecovered makes the next failure of every album that worked news again.
func (a *App) clearRecovered(results []albumRunResult) {
	for _, result := range results {
		if result.failureText() == "" {
			a.reported.Clear(result.failureSource())
		}
	}
}
