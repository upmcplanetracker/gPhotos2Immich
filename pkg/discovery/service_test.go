package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
)

type harness struct {
	cfg        *config.Config
	library    []gphotosweb.Album
	persisted  []config.GooglePhotosConfig
	persistErr error
	listPath   string
	reloads    int
	svc        *Service
}

func newHarness(t *testing.T, discovery config.AlbumDiscoveryConfig) *harness {
	t.Helper()
	h := &harness{cfg: &config.Config{DataDir: t.TempDir(), AlbumDiscovery: discovery}}
	h.svc = &Service{
		Config: func() *config.Config { return h.cfg },
		List: func(_ context.Context, path string) ([]gphotosweb.Album, error) {
			h.listPath = path
			return h.library, nil
		},
		Persist: func(albums []config.GooglePhotosConfig) ([]config.GooglePhotosConfig, error) {
			if h.persistErr != nil {
				return nil, h.persistErr
			}
			h.persisted = append(h.persisted, albums...)
			h.cfg.GooglePhotos = append(h.cfg.GooglePhotos, albums...)
			return albums, nil
		},
		OnAdded: func() { h.reloads++ },
	}
	return h
}

func (h *harness) scan(t *testing.T) Result {
	t.Helper()
	result, err := h.svc.Scan(context.Background())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return result
}

func TestFirstScanRecordsBaselineThenAddsNewLinkedAlbums(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true, SyncInterval: "3h"})
	h.library = []gphotosweb.Album{{Key: "OLD", Title: "Old", ShareURL: "https://l/old"}}

	first := h.scan(t)
	if !first.Baseline || len(first.Added) != 0 || h.reloads != 0 {
		t.Fatalf("first scan = %+v", first)
	}

	h.library = append(h.library,
		gphotosweb.Album{Key: "NEW", Title: "New", ShareURL: "https://l/new"},
		gphotosweb.Album{Key: "NOLINK", Title: "No link"},
	)
	second := h.scan(t)
	if second.Baseline || len(second.Added) != 1 {
		t.Fatalf("second scan = %+v", second)
	}
	got := second.Added[0]
	if got.GoogleAlbumKey != "NEW" || got.URL != "https://l/new" || got.Source != config.AlbumSourceAuto || got.SyncInterval != "3h" || got.AlbumName != "New" {
		t.Fatalf("added entry = %+v", got)
	}
	if h.reloads != 1 {
		t.Fatalf("reloads = %d", h.reloads)
	}

	// The album without a link is picked up once it gets one.
	h.library[2].ShareURL = "https://l/nolink"
	third := h.scan(t)
	if len(third.Added) != 1 || third.Added[0].GoogleAlbumKey != "NOLINK" {
		t.Fatalf("third scan = %+v", third)
	}
}

func TestRemovedAlbumIsNotAddedAgain(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true, AddExisting: true})
	h.library = []gphotosweb.Album{{Key: "A", ShareURL: "https://l/a"}}
	if added := h.scan(t).Added; len(added) != 1 {
		t.Fatalf("addExisting should add on first scan, got %+v", added)
	}
	h.cfg.GooglePhotos = nil // user removed it
	if added := h.scan(t).Added; len(added) != 0 {
		t.Fatalf("removed album was re-added: %+v", added)
	}
}

func TestAlreadyConfiguredAlbumsAreSkipped(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true, AddExisting: true})
	h.cfg.GooglePhotos = []config.GooglePhotosConfig{{URL: "https://l/manual"}}
	h.library = []gphotosweb.Album{{Key: "M", ShareURL: "https://l/manual"}}
	if added := h.scan(t).Added; len(added) != 0 {
		t.Fatalf("manual album duplicated: %+v", added)
	}
}

func TestAccountChangeStartsNewBaselineAndUsesAccountCookies(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true})
	h.cfg.Accounts = []config.AccountMapping{{ID: "b", ImmichUserID: "u2", WebCookiesFile: "./data/b.txt"}}
	h.library = []gphotosweb.Album{{Key: "X", ShareURL: "https://l/x"}}
	h.scan(t)
	h.cfg.AlbumDiscovery.AccountID = "b"
	result := h.scan(t)
	if !result.Baseline || len(result.Added) != 0 {
		t.Fatalf("account change should record a new baseline, got %+v", result)
	}
	if h.listPath != "./data/b.txt" {
		t.Fatalf("listed with %q", h.listPath)
	}
}

func TestPersistFailureRetriesNextScan(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true})
	h.scan(t) // empty baseline
	h.library = []gphotosweb.Album{{Key: "N", ShareURL: "https://l/n"}}
	h.persistErr = errors.New("disk full")
	if _, err := h.svc.Scan(context.Background()); err == nil {
		t.Fatal("expected persist error")
	}
	h.persistErr = nil
	if added := h.scan(t).Added; len(added) != 1 {
		t.Fatalf("album should be retried, got %+v", added)
	}
}

func TestListErrorIsReturned(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true})
	h.svc.List = func(context.Context, string) ([]gphotosweb.Album, error) {
		return nil, gphotosweb.ErrNoSession
	}
	if _, err := h.svc.Scan(context.Background()); !errors.Is(err, gphotosweb.ErrNoSession) {
		t.Fatalf("err = %v", err)
	}
}

// A damaged state file must neither stop discovery for good nor bring back
// albums the user removed.
func TestDamagedStateStartsNewBaseline(t *testing.T) {
	h := newHarness(t, config.AlbumDiscoveryConfig{Enabled: true, AddExisting: true})
	path := filepath.Join(h.cfg.DataDir, stateFile)
	if err := os.WriteFile(path, []byte(`{"account":"./da`), 0600); err != nil {
		t.Fatal(err)
	}
	h.library = []gphotosweb.Album{{Key: "REMOVED", ShareURL: "https://l/r"}}
	if result := h.scan(t); !result.Baseline || len(result.Added) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if moved, _ := filepath.Glob(path + ".corrupt-*"); len(moved) != 1 {
		t.Fatalf("damaged file not kept: %v", moved)
	}
	h.library = append(h.library, gphotosweb.Album{Key: "NEW", ShareURL: "https://l/n"})
	if added := h.scan(t).Added; len(added) != 1 || added[0].GoogleAlbumKey != "NEW" {
		t.Fatalf("added = %+v", added)
	}
}
