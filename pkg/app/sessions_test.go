package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/preflight"
)

// scriptedSession answers each check with the next error; the last one stays.
type scriptedSession struct{ answers *[]error }

func (s scriptedSession) Available() bool { return true }
func (s scriptedSession) Validate(context.Context) (gphotosweb.Session, error) {
	answer := (*s.answers)[0]
	if len(*s.answers) > 1 {
		*s.answers = (*s.answers)[1:]
	}
	return gphotosweb.Session{}, answer
}

type countedNotes struct{ sent []immich.Notification }

func (c *countedNotes) CreateNotification(_ context.Context, n immich.Notification) error {
	c.sent = append(c.sent, n)
	return nil
}

func TestExpiredSessionIsReportedOnce(t *testing.T) {
	app := newTestApp(t, "http://immich.test/api")
	notes := &countedNotes{}
	cfg := &config.Config{
		ApiURL: "http://immich.test/api", DataDir: app.Config().DataDir,
		Accounts:      []config.AccountMapping{{ID: "eric", Name: "Eric", ImmichUserID: "u", ImmichAPIKey: "k", WebCookiesFile: "x-cookies.txt"}},
		Notifications: config.NotificationsConfig{Immich: true, OnSyncFailed: true},
	}
	answers := []error{gphotosweb.ErrNoSession}
	checks := 0
	app.preflightRunnerFactory = func(cfg *config.Config) *preflight.Runner {
		checks++
		return &preflight.Runner{Cfg: cfg, NewWeb: func(string) preflight.WebProbe { return scriptedSession{&answers} }}
	}
	use := func() {
		app.UpdateConfig(cfg)
		app.Notifier.SetImmichTarget(notes, "u")
	}
	reported := map[string]time.Time{}
	check := func(what string, wantSent int, script ...error) {
		t.Helper()
		if len(script) > 0 {
			answers = script
		}
		app.checkSessions(context.Background(), reported, 0)
		if len(notes.sent) != wantSent {
			t.Fatalf("%s: %d notifications, want %d", what, len(notes.sent), wantSent)
		}
	}

	use()
	check("turned off", 0)
	if checks != 0 {
		t.Fatal("Google is asked although nobody wants the alert")
	}
	cfg.Notifications.OnSessionExpired = true
	use()
	check("Google can't be reached", 0, errors.New("timeout"))
	check("one odd answer", 0, gphotosweb.ErrNoSession, nil)
	check("expired", 1, gphotosweb.ErrNoSession)
	check("still expired", 1)
	check("unreachable meanwhile", 1, errors.New("timeout"))
	check("still expired after that", 1, gphotosweb.ErrNoSession)
	for account := range reported {
		reported[account] = time.Now().Add(-sessionRemindEvery)
	}
	check("a week later", 2)
	check("renewed", 2, nil)
	check("expired again", 3, gphotosweb.ErrNoSession)
	if n := notes.sent[0]; n.Title != "Google session expired" || n.Level != "error" {
		t.Fatalf("notification = %+v", n)
	}
}
