package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/notify"
)

func TestAlbumRetryDelays(t *testing.T) {
	daily := config.GooglePhotosConfig{URL: "a", SyncInterval: "24h"}
	short := config.GooglePhotosConfig{URL: "b", SyncInterval: "10m"}
	due := []config.GooglePhotosConfig{daily, daily, short}
	r := albumRetries{}
	failed := map[string]bool{"a": true, "b": true}
	for i, want := range []time.Duration{15 * time.Minute, time.Hour, 4 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		r.update(due, failed)
		if got := r.delay(daily); got != want {
			t.Errorf("failure %d: delay = %s, want %s", i+1, got, want)
		}
		if got := r.delay(short); got != 10*time.Minute {
			t.Errorf("failure %d: a retry never waits longer than the interval, got %s", i+1, got)
		}
	}
	r.update(due, nil)
	r.update(due, failed)
	if got := r.delay(daily); got != 15*time.Minute {
		t.Errorf("after a success the retries start over, got %s", got)
	}
}

// startApp runs the sync loop with one daily album whose scrape is answered by
// result, and returns a function that stops it.
func startApp(t *testing.T, app *App, site *fakeSite, result func(run int) (*googlephotos.Album, error)) func() {
	t.Helper()
	site.media["/users/me"] = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"id":"u","name":"n"}`) }
	link := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(link.Close)
	app.Cfg.GooglePhotos = []config.GooglePhotosConfig{{URL: link.URL, SyncInterval: "24h"}}
	var mu sync.Mutex
	run := 0
	old := scrapeAlbum
	scrapeAlbum = func(context.Context, *googlephotos.Client, string) (*googlephotos.Album, error) {
		mu.Lock()
		run++
		n := run
		mu.Unlock()
		return result(n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	return func() { cancel(); <-done; scrapeAlbum = old }
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

// U2: one outage while a daily album was due skipped it for a whole day.
func TestFailedAlbumRunsAgainSoon(t *testing.T) {
	site, _, app := newSite(t)
	stop := startApp(t, app, site, func(int) (*googlephotos.Album, error) { return nil, errors.New("network is down") })
	defer stop()
	eventually(t, "the next sync", func() bool { return !app.NextSync().IsZero() })
	if in := time.Until(app.NextSync()); in > 16*time.Minute {
		t.Fatalf("next sync in %s", in)
	}
}

// countNotifications makes the fake Immich accept notifications, which the sync
// loop sends through the main connection.
func countNotifications(app *App, site *fakeSite) func() int {
	site.media["/admin/notifications"] = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{}`) }
	app.Cfg.Notifications = config.NotificationsConfig{Immich: true, OnSyncFailed: true}
	app.Notifier = notify.New(nil, app.Cfg.Notifications, app.Logger)
	return func() int { return site.count("POST /admin/notifications") }
}

// U9: the retries of one failure are one message.
func TestSyncFailureIsNotifiedOnce(t *testing.T) {
	old := retryDelays
	retryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { retryDelays = old }()
	site, _, app := newSite(t)
	notified := countNotifications(app, site)
	runs := make(chan int, 10)
	stop := startApp(t, app, site, func(n int) (*googlephotos.Album, error) {
		runs <- n
		return nil, errors.New("network is down")
	})
	eventually(t, "all retries", func() bool { return len(runs) == 4 && !app.NextSync().IsZero() })
	stop()
	if n := notified(); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}
}

func TestShutdownDuringASyncIsNotAFailure(t *testing.T) {
	site, _, app := newSite(t)
	notified := countNotifications(app, site)
	started, release := make(chan struct{}), make(chan struct{})
	stop := startApp(t, app, site, func(int) (*googlephotos.Album, error) {
		close(started)
		<-release
		return nil, context.Canceled
	})
	<-started
	go func() { time.Sleep(50 * time.Millisecond); close(release) }()
	stop()
	if n := notified(); n != 0 {
		t.Fatalf("%d notifications for a normal stop", n)
	}
}

func TestFailuresAreReportedOncePerAlbum(t *testing.T) {
	app := newTestApp(t, "http://immich.test")
	a := albumRunResult{Key: "a", Err: errors.New("HTTP 500 request 8f2a")}
	b := albumRunResult{Key: "b", Err: errors.New("no list")}
	if !app.failuresAreNews([]albumRunResult{a}) {
		t.Fatal("a first failure is news")
	}
	app.recordFailures([]albumRunResult{a})
	a.Err = errors.New("HTTP 500 request 91bc")
	if app.failuresAreNews([]albumRunResult{a}) {
		t.Error("the same failure with another request ID is not news")
	}
	if !app.failuresAreNews([]albumRunResult{a, b}) {
		t.Error("another album is news")
	}
	app.clearRecovered([]albumRunResult{{Key: "a", Added: 1}})
	if !app.failuresAreNews([]albumRunResult{a}) {
		t.Error("a failure after a success is news")
	}
}

// U7: after a large import Immich needs longer than one wait to extract the
// metadata. Written earlier, the description is overwritten by the extraction.
func TestDescriptionWaitsForASlowExtraction(t *testing.T) {
	oldWait, oldPoll, oldGiveUp := extractionWait, extractionPoll, extractionGiveUp
	extractionWait, extractionPoll = 10*time.Millisecond, time.Millisecond
	defer func() { extractionWait, extractionPoll, extractionGiveUp = oldWait, oldPoll, oldGiveUp }()
	var mu sync.Mutex
	extracted, early, written := false, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPatch {
			if written++; !extracted {
				early++
			}
			io.WriteString(w, `{}`)
			return
		}
		if extracted {
			io.WriteString(w, `{"id":"a","hasMetadata":true}`)
		} else {
			io.WriteString(w, `{"id":"a","hasMetadata":false}`)
		}
	}))
	defer server.Close()
	app := newTestApp(t, server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.queueDescription(descriptionUpdate{assetID: "a", description: "d", waitForMetadata: true, force: true})
	go app.descriptionWorker(ctx)
	time.Sleep(100 * time.Millisecond) // several waits
	mu.Lock()
	extracted = true
	mu.Unlock()
	eventually(t, "the description", func() bool { return len(app.pending.list()) == 0 })
	mu.Lock()
	if early != 0 || written != 1 {
		t.Errorf("written %d times, %d before the extraction", written, early)
	}
	extracted = false
	mu.Unlock()

	// An asset whose metadata never comes gets its description in the end.
	extractionGiveUp = 30 * time.Millisecond
	app.queueDescription(descriptionUpdate{assetID: "b", description: "d", waitForMetadata: true, force: true})
	eventually(t, "the second description", func() bool { return len(app.pending.list()) == 0 })
}
