// Package heartbeat logs a line when the application has been silent for a
// while, so an idle container can be told apart from a hung one.
package heartbeat

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/logfmt"
)

// Quiet is the default for how long the log must be silent before a heartbeat
// is written.
const Quiet = time.Hour

// ParseMinutes reads LOG_HEARTBEAT_MINUTES: empty means Quiet and 0 turns the
// heartbeat off (a zero duration).
func ParseMinutes(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return Quiet, nil
	}
	minutes, err := strconv.ParseUint(value, 10, 31)
	if err != nil {
		return 0, fmt.Errorf("LOG_HEARTBEAT_MINUTES must be a whole number of minutes (0 = off), got %q", value)
	}
	return time.Duration(minutes) * time.Minute, nil
}

// Check is one scheduled job: the time it next runs, or a State such as
// "running". With neither, the job is left out of the heartbeat.
type Check struct {
	Name  string // log key, for example "next_sync"
	At    time.Time
	State string
}

// Monitor writes a heartbeat after After without any other log output.
type Monitor struct {
	// After is the quiet period; zero means Quiet.
	After time.Duration
	// Checks returns the scheduled jobs at the time of a heartbeat.
	Checks func() []Check
	// Log writes one line; the caller adds the timestamp.
	Log func(line string)

	mu   sync.Mutex
	last time.Time
}

// Touch records that something was written to the log.
func (m *Monitor) Touch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = time.Now()
}

// due reports how long the log has been silent at now, and how long is left
// until a heartbeat is due. A due heartbeat restarts the quiet period.
func (m *Monitor) due(now time.Time) (quiet, wait time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last.IsZero() {
		m.last = now
	}
	quiet = now.Sub(m.last)
	after := m.After
	if after <= 0 {
		after = Quiet
	}
	if quiet < after {
		return quiet, after - quiet
	}
	m.last = now
	return quiet, 0
}

// Run writes heartbeats until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	for {
		quiet, wait := m.due(time.Now())
		if wait == 0 {
			var checks []Check
			if m.Checks != nil {
				checks = m.Checks()
			}
			m.Log(Line(time.Now(), quiet, checks))
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Line formats a heartbeat: the silent period, then the time of each
// scheduled job and how long until it runs.
func Line(now time.Time, quiet time.Duration, checks []Check) string {
	var b strings.Builder
	fmt.Fprintf(&b, "msg=\"Heartbeat\" quiet_for=%s", quiet.Round(time.Second))
	scheduled := false
	for _, c := range checks {
		if c.State != "" {
			scheduled = true
			fmt.Fprintf(&b, " %s=%s", c.Name, c.State)
			continue
		}
		if c.At.IsZero() {
			continue
		}
		scheduled = true
		in := max(c.At.Sub(now), 0).Round(time.Second)
		fmt.Fprintf(&b, " %s=%s %s_in=%s", c.Name, logfmt.Timestamp(c.At.In(now.Location())), c.Name, in)
	}
	if !scheduled {
		b.WriteString(" next_check=none")
	}
	return b.String()
}
