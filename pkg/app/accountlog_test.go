package app

import (
	"bytes"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
)

func TestAccountLabel(t *testing.T) {
	app := newTestApp(t, "http://immich.test/api")
	app.UpdateConfig(&config.Config{
		ApiURL:  "http://immich.test/api",
		DataDir: app.Config().DataDir,
		Accounts: []config.AccountMapping{
			{ID: "eric", Name: "Eric Rickin", ImmichUserID: "u-eric", ImmichAPIKey: "key-eric"},
			{ID: "missy", Name: "Melissa Marks", ImmichUserID: "u-missy", ImmichAPIKey: "key-missy"},
			{ID: "grandpa", Name: "Grandpa", ImmichUserID: "u-gp"},
		},
		DefaultImportAccount: "eric",
	})
	tests := map[string]string{
		"":        "Eric Rickin",   // no import owner: default import account
		"missy":   "Melissa Marks", // owner by account id
		"u-missy": "Melissa Marks", // owner by Immich user id
		"grandpa": "Eric Rickin",   // owner without a key imports with the main key
		"unknown": "Eric Rickin",   // unknown owner falls back like immichClientFor
	}
	for owner, want := range tests {
		if got := app.accountLabel(config.GooglePhotosConfig{ImmichAccountID: owner}); got != want {
			t.Errorf("owner %q: label = %q, want %q", owner, got, want)
		}
	}
}

func TestAccountLabelWithoutAccounts(t *testing.T) {
	app := newTestApp(t, "http://immich.test/api")
	if got := app.accountLabel(config.GooglePhotosConfig{}); got != mainAccountLabel {
		t.Fatalf("before connecting: %q", got)
	}
	app.immichUserName = "Eric Rickin"
	if got := app.accountLabel(config.GooglePhotosConfig{}); got != "Eric Rickin" {
		t.Fatalf("after connecting: %q", got)
	}
}

func TestLogCycleTotalsPerAccount(t *testing.T) {
	app := newTestApp(t, "http://immich.test/api")
	var buf bytes.Buffer
	app.Logger = newLogger(&buf, slog.LevelInfo)

	app.logCycleTotals([]albumRunResult{
		{Album: "the fam", Account: "Eric Rickin", Added: 33, Skipped: 403},
		{Album: "trip", Account: "Eric Rickin", Added: 2, Skipped: 10, Failed: 1},
		{Album: "hers", Account: "Melissa Marks", Added: 5, Err: errors.New("scrape failed")},
	})

	out := buf.String()
	for _, want := range []string{
		`msg="Sync totals" account="Eric Rickin" albums=2 albums_failed=0 added=35 skipped=413 failed=1`,
		`msg="Sync totals" account="Melissa Marks" albums=1 albums_failed=1 added=5 skipped=0 failed=0`,
		`msg="Sync cycle finished" accounts=2 albums=3 albums_failed=1 added=40 skipped=413 failed=1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Index(out, "Eric Rickin") > strings.Index(out, "Melissa Marks") {
		t.Error("accounts are not sorted by name")
	}
	// Every line starts with a full timestamp: date, time and UTC offset.
	stamp := regexp.MustCompile(`^time=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(Z|[+-]\d{2}:\d{2}) `)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !stamp.MatchString(line) {
			t.Errorf("line without a full timestamp: %q", line)
		}
	}
}
