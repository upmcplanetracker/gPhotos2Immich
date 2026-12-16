package heartbeat

import (
	"testing"
	"time"
)

func TestLine(t *testing.T) {
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.FixedZone("EST", -5*3600))
	got := Line(now, time.Hour, []Check{
		{Name: "next_sync", At: now.Add(3*time.Hour + 30*time.Minute).UTC()},
		{Name: "next_album_scan"},
		{Name: "next_upload_check", At: now.Add(-time.Second)},
	})
	want := `msg="Heartbeat" quiet_for=1h0m0s` +
		` next_sync=2026-12-14T22:30:00-05:00 next_sync_in=3h30m0s` +
		` next_upload_check=2026-12-14T18:59:59-05:00 next_upload_check_in=0s`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestLineRunning(t *testing.T) {
	got := Line(time.Now(), time.Hour, []Check{{Name: "sync", State: "running"}})
	if want := `msg="Heartbeat" quiet_for=1h0m0s sync=running`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestLineNothingScheduled(t *testing.T) {
	got := Line(time.Now(), time.Hour, nil)
	if want := `msg="Heartbeat" quiet_for=1h0m0s next_check=none`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestDue(t *testing.T) {
	m := &Monitor{}
	start := time.Now()
	if _, wait := m.due(start); wait != Quiet {
		t.Fatalf("first wait = %s", wait)
	}
	if _, wait := m.due(start.Add(59 * time.Minute)); wait != time.Minute {
		t.Fatalf("wait = %s, want 1m", wait)
	}
	if quiet, wait := m.due(start.Add(Quiet)); wait != 0 || quiet != Quiet {
		t.Fatalf("quiet = %s wait = %s, want due", quiet, wait)
	}
	// The heartbeat restarts the quiet period.
	if _, wait := m.due(start.Add(Quiet)); wait != Quiet {
		t.Fatalf("wait after heartbeat = %s", wait)
	}
}

func TestParseMinutes(t *testing.T) {
	for in, want := range map[string]time.Duration{"": Quiet, "0": 0, " 15 ": 15 * time.Minute} {
		if got, err := ParseMinutes(in); err != nil || got != want {
			t.Errorf("ParseMinutes(%q) = %s, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"-1", "1.5", "1h"} {
		if _, err := ParseMinutes(in); err == nil {
			t.Errorf("ParseMinutes(%q): want an error", in)
		}
	}
}

func TestDueCustomAfter(t *testing.T) {
	m := &Monitor{After: 15 * time.Minute}
	start := time.Now()
	if _, wait := m.due(start); wait != 15*time.Minute {
		t.Fatalf("wait = %s, want 15m", wait)
	}
}
