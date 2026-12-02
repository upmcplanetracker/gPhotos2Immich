package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/preflight"
)

// switchableImmich accepts every key except "key-missy" while rejectMissy is set.
type switchableImmich struct {
	key         string
	rejectMissy *atomic.Bool
}

func (s switchableImmich) GetUserOnce(context.Context) (string, string, error) {
	if s.key == "key-missy" {
		if s.rejectMissy.Load() {
			return "", "", &immich.HTTPError{StatusCode: 401, Status: "401 Unauthorized"}
		}
		return "u-missy", "Missy", nil
	}
	return "u-eric", "Eric", nil
}

func (s switchableImmich) MyAPIKeyPermissions(context.Context) ([]string, error) {
	return []string{"all"}, nil
}

type noSession struct{}

func (noSession) Available() bool { return false }
func (noSession) Validate(context.Context) (gphotosweb.Session, error) {
	return gphotosweb.Session{}, nil
}

func newPreflightApp(t *testing.T) (*App, *atomic.Bool, config.GooglePhotosConfig, config.GooglePhotosConfig) {
	t.Helper()
	links := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(links.Close)

	ericAlbum := config.GooglePhotosConfig{URL: links.URL + "/eric", AlbumName: "Eric's", SyncInterval: "4h"}
	missyAlbum := config.GooglePhotosConfig{URL: links.URL + "/missy", AlbumName: "Missy's", SyncInterval: "2h", ImmichAccountID: "missy"}
	app := newTestApp(t, "http://immich.test/api")
	app.UpdateConfig(&config.Config{
		ApiURL:  "http://immich.test/api",
		DataDir: app.Config().DataDir,
		Accounts: []config.AccountMapping{
			{ID: "eric", Name: "Eric", ImmichUserID: "u-eric", ImmichAPIKey: "key-eric"},
			{ID: "missy", Name: "Missy", ImmichUserID: "u-missy", ImmichAPIKey: "key-missy"},
		},
		DefaultImportAccount: "eric",
		GooglePhotos:         []config.GooglePhotosConfig{ericAlbum, missyAlbum},
	})
	drain(app.configCh)

	reject := &atomic.Bool{}
	reject.Store(true)
	app.preflightRunnerFactory = func(cfg *config.Config) *preflight.Runner {
		return &preflight.Runner{
			Cfg: cfg,
			NewImmich: func(_, key string) preflight.ImmichProbe {
				return switchableImmich{key: key, rejectMissy: reject}
			},
			NewWeb: func(string) preflight.WebProbe { return noSession{} },
			HTTP:   links.Client(),
			Logger: app.Logger,
		}
	}
	return app, reject, ericAlbum, missyAlbum
}

func drain(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestSkipBlockedAlbumsWithoutReportRunsEverything(t *testing.T) {
	app := newTestApp(t, "http://immich.test/api")
	due := []config.GooglePhotosConfig{{URL: "https://photos.app.goo.gl/a"}}
	earliest := time.Now().Add(time.Hour)
	got, gotEarliest := app.skipBlockedAlbums(due, map[string]time.Time{}, earliest)
	if len(got) != 1 || !gotEarliest.Equal(earliest) {
		t.Fatalf("got %d albums, earliest %v", len(got), gotEarliest)
	}
}

func TestPreflightSkipsAndRequeuesBlockedAlbum(t *testing.T) {
	app, reject, ericAlbum, missyAlbum := newPreflightApp(t)

	report := app.RunPreflight(context.Background())
	if app.Preflight() != report {
		t.Fatal("report not stored")
	}
	if _, blocked := report.Blocked(missyAlbum.ScheduleKey()); !blocked {
		t.Fatalf("missy's album not blocked: %+v", report.Checks)
	}

	nextRun := map[string]time.Time{}
	earliest := time.Now().Add(24 * time.Hour)
	before := time.Now()
	run, earliest := app.skipBlockedAlbums([]config.GooglePhotosConfig{ericAlbum, missyAlbum}, nextRun, earliest)
	if len(run) != 1 || run[0].ScheduleKey() != ericAlbum.ScheduleKey() {
		t.Fatalf("runnable = %+v", run)
	}
	next := nextRun[missyAlbum.ScheduleKey()]
	if next.Before(before.Add(2*time.Hour)) || next.After(time.Now().Add(2*time.Hour)) {
		t.Fatalf("skipped album rescheduled at %v, want its 2h interval", next)
	}
	if !earliest.Equal(next) {
		t.Fatalf("earliest = %v, want %v", earliest, next)
	}
	if keys := app.takeUnblocked(); len(keys) != 0 {
		t.Fatalf("nothing should be unblocked yet: %v", keys)
	}

	// Fixing the key and re-running clears the block and wakes the loop.
	reject.Store(false)
	drain(app.configCh)
	report = app.RunPreflight(context.Background())
	if _, blocked := report.Blocked(missyAlbum.ScheduleKey()); blocked {
		t.Fatal("album still blocked after the key was fixed")
	}
	keys := app.takeUnblocked()
	if len(keys) != 1 || keys[0] != missyAlbum.ScheduleKey() {
		t.Fatalf("unblocked = %v", keys)
	}
	select {
	case <-app.configCh:
	default:
		t.Fatal("sync loop was not woken")
	}
	if keys := app.takeUnblocked(); len(keys) != 0 {
		t.Fatalf("unblocked keys are not cleared: %v", keys)
	}
}

func TestSchedulePreflightWaitsForFirstRun(t *testing.T) {
	app, _, _, _ := newPreflightApp(t)
	app.UpdateConfig(app.Config())
	app.preflightMu.Lock()
	timer := app.preflightTimer
	app.preflightMu.Unlock()
	if timer != nil {
		t.Fatal("a re-check was scheduled before the first preflight run")
	}

	app.RunPreflight(context.Background())
	app.UpdateConfig(app.Config())
	app.preflightMu.Lock()
	timer = app.preflightTimer
	app.preflightMu.Unlock()
	if timer == nil {
		t.Fatal("config change after the first run did not schedule a re-check")
	}
	timer.Stop()
}

func TestAlbumInterval(t *testing.T) {
	cases := map[string]time.Duration{"4h": 4 * time.Hour, "90m": 90 * time.Minute, "": 24 * time.Hour, "nope": 24 * time.Hour, "0s": 24 * time.Hour, "-1h": 24 * time.Hour}
	for in, want := range cases {
		if got := albumInterval(config.GooglePhotosConfig{SyncInterval: in}); got != want {
			t.Errorf("albumInterval(%q) = %v, want %v", in, got, want)
		}
	}
}
