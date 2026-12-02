package config

import (
	"strings"
	"testing"
	"time"
)

func TestScheduleKeyAndIsPrivate(t *testing.T) {
	link := GooglePhotosConfig{URL: "https://photos.app.goo.gl/abc", GoogleAlbumKey: "K1"}
	if link.IsPrivate() {
		t.Fatal("an entry with a URL is not private")
	}
	if got := link.ScheduleKey(); got != "https://photos.app.goo.gl/abc" {
		t.Fatalf("ScheduleKey = %q", got)
	}
	private := GooglePhotosConfig{GoogleAlbumKey: " K2 "}
	if !private.IsPrivate() {
		t.Fatal("an entry with only a key is private")
	}
	if got := private.ScheduleKey(); got != "private:K2" {
		t.Fatalf("ScheduleKey = %q", got)
	}
	if got := (GooglePhotosConfig{}).ScheduleKey(); got != "" {
		t.Fatalf("empty entry ScheduleKey = %q", got)
	}
}

func TestValidatePrivateAlbumEntries(t *testing.T) {
	cases := []struct {
		name    string
		gp      GooglePhotosConfig
		wantErr string
	}{
		{"private ok", GooglePhotosConfig{GoogleAlbumKey: "K", Source: AlbumSourcePicker}, ""},
		{"no url no key", GooglePhotosConfig{}, "url is required"},
		{"private upload", GooglePhotosConfig{GoogleAlbumKey: "K", UploadToGoogle: true, ImmichAlbumID: "a"}, "needs a share link"},
		{"bad source", GooglePhotosConfig{URL: "u", Source: "robot"}, "source must be"},
		{"auto source", GooglePhotosConfig{URL: "u", Source: AlbumSourceAuto}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{GooglePhotos: []GooglePhotosConfig{tc.gp}}
			err := cfg.ValidateSettings()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestAlbumDiscoveryDefaultsAndValidation(t *testing.T) {
	var d AlbumDiscoveryConfig
	if d.EffectiveInterval() != 6*time.Hour {
		t.Fatalf("default interval = %v", d.EffectiveInterval())
	}
	if d.EffectiveSyncInterval() != "12h" {
		t.Fatalf("default sync interval = %q", d.EffectiveSyncInterval())
	}
	d.Interval = "1m"
	if d.EffectiveInterval() != 15*time.Minute {
		t.Fatalf("interval should be clamped to 15m, got %v", d.EffectiveInterval())
	}
	cfg := &Config{AlbumDiscovery: AlbumDiscoveryConfig{Interval: "soon"}}
	if err := cfg.ValidateSettings(); err == nil || !strings.Contains(err.Error(), "albumDiscovery.interval") {
		t.Fatalf("expected interval error, got %v", err)
	}
	cfg = &Config{AlbumDiscovery: AlbumDiscoveryConfig{SyncInterval: "-1h"}}
	if err := cfg.ValidateSettings(); err == nil || !strings.Contains(err.Error(), "albumDiscovery.syncInterval") {
		t.Fatalf("expected sync interval error, got %v", err)
	}
}

func TestReadConfigKeepsLibraryFields(t *testing.T) {
	path := writeTestConfig(t, `{
		"apiURL": "http://immich/api", "apiKey": "k",
		"albumDiscovery": {"enabled": true, "accountId": " lotte ", "interval": " 2h "},
		"googlePhotos": [{"googleAlbumKey": " K ", "source": " Picker "}]
	}`)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AlbumDiscovery.Enabled || cfg.AlbumDiscovery.AccountID != "lotte" || cfg.AlbumDiscovery.Interval != "2h" {
		t.Fatalf("discovery not read: %+v", cfg.AlbumDiscovery)
	}
	gp := cfg.GooglePhotos[0]
	if gp.GoogleAlbumKey != "K" || gp.Source != AlbumSourcePicker || !gp.IsPrivate() {
		t.Fatalf("album not normalized: %+v", gp)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("private entry should validate: %v", err)
	}
}

func TestWebCookiesFileFor(t *testing.T) {
	cfg := &Config{
		DefaultImportAccount: "a",
		Accounts: []AccountMapping{
			{ID: "a", ImmichUserID: "u1", ImmichAPIKey: "k1", WebCookiesFile: "./data/a.txt"},
			{ID: "b", ImmichUserID: "u2", GoogleEmail: "b@example.com"},
		},
	}
	if got := cfg.WebCookiesFileFor(""); got != "./data/a.txt" {
		t.Fatalf("default = %q", got)
	}
	if got := cfg.WebCookiesFileFor("a"); got != "./data/a.txt" {
		t.Fatalf("a = %q", got)
	}
	if got := cfg.WebCookiesFileFor("u2"); got != "./data/gphotos-web-cookies-b.txt" {
		t.Fatalf("b = %q", got)
	}
	if got := cfg.WebCookiesFileFor("missing"); got != "./data/a.txt" {
		t.Fatalf("unknown account should fall back to default, got %q", got)
	}
}
