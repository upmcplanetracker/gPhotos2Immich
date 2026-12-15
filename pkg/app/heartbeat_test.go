package app

import (
	"testing"
	"time"
)

func TestEarliestRun(t *testing.T) {
	if got := earliestRun(nil); !got.IsZero() {
		t.Fatalf("empty schedule = %s, want zero", got)
	}
	now := time.Now()
	// Beyond 24h must be reported as is, not capped like the loop's wait.
	got := earliestRun(map[string]time.Time{"a": now.Add(72 * time.Hour), "b": now.Add(48 * time.Hour)})
	if !got.Equal(now.Add(48 * time.Hour)) {
		t.Fatalf("earliest = %s", got)
	}
}
