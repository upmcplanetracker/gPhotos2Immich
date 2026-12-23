package discovery

import (
	"context"
	"errors"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
)

func (h *harness) run(t *testing.T) time.Duration {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.svc.Run(ctx); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); h.svc.NextScan().IsZero(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no scan scheduled")
		}
	}
	cancel()
	<-done
	return time.Until(h.svc.NextScan())
}

// U15: the time of the last scan was stored but never read, so every restart
// listed the whole library again.
func TestRestartContinuesTheScanSchedule(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true, Interval: "6h"})
	scans := 0
	list := h.svc.List
	h.svc.List = func(ctx context.Context, path string) ([]gphotosweb.Album, error) {
		scans++
		return list(ctx, path)
	}
	h.run(t)
	restarted := *h
	restarted.svc = &Service{Config: h.svc.Config, List: h.svc.List, Persist: h.svc.Persist}
	if in := restarted.run(t); scans != 1 || in < 5*time.Hour || in > 6*time.Hour {
		t.Fatalf("scans = %d, next in %s", scans, in)
	}
}

// U2: a scan that fails runs again soon, not after a whole interval.
func TestFailedScanIsRepeatedSoon(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true, Interval: "24h"})
	h.svc.List = func(context.Context, string) ([]gphotosweb.Album, error) { return nil, errors.New("down") }
	if in := h.run(t); in > 15*time.Minute {
		t.Fatalf("next scan in %s", in)
	}
	for failures, want := range map[int]time.Duration{0: 24 * time.Hour, 1: 15 * time.Minute, 3: 4 * time.Hour, 4: 24 * time.Hour} {
		if got := wait(24*time.Hour, failures); got != want {
			t.Errorf("wait after %d failures = %s, want %s", failures, got, want)
		}
	}
}
