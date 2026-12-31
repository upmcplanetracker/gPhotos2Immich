package app

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/privateimport"
)

func day(d int) time.Time { return time.Date(2026, 7, d, 12, 0, 0, 0, time.UTC) }

func TestPreviewCountsWhatASyncWouldDo(t *testing.T) {
	library, server, app := newLibrary(t,
		&libraryAsset{ID: "a1", Name: "gp_in.jpg", Type: "IMAGE", InAlbum: true},
		&libraryAsset{ID: "a2", Name: "gp_lib.jpg", Type: "IMAGE"},
		&libraryAsset{ID: "own", Name: "IMG_1.jpg", Type: "IMAGE", InAlbum: true},
		&libraryAsset{ID: "orig", Name: "IMG_2.jpg", Type: "IMAGE", SHA1: originalSHA1})
	app.Cfg.SkipVideos, app.Cfg.StrictMetadata, app.Cfg.ReuseExistingFiles = true, true, true
	app.State.Set("gp_own", "own")
	app.State.Set("gp_del", "deleted-asset")
	photos := []googlephotos.Photo{
		{ID: "in", TakenAt: day(1)},
		{ID: "lib", TakenAt: day(1)},
		{ID: "own", TakenAt: day(1)},
		{ID: "del", TakenAt: day(1)},
		{ID: "orig", TakenAt: day(1), FileHash: originalSHA1},
		{ID: "nodate"},
		{ID: "video", TakenAt: day(1), IsVideo: true},
		{ID: "p", TakenAt: day(3), URL: server.URL + "/photo", FileHash: strings.Repeat("0", 40)},
	}
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: photos}, nil)
	entries := app.State.Count()

	got, err := app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"})
	if err != nil {
		t.Fatal(err)
	}
	want := &Preview{Title: "Trip", Items: 8, ImmichAlbum: "Trip", NewPhotos: 1, NewFrom: "2026-07-03", NewTo: "2026-07-03",
		InAlbum: 2, ToAlbum: 2, Deleted: 1, NoDate: 1, VideosOff: 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if calls := library.takeCalls(); calls != "check" {
		t.Fatalf("a preview made these calls: %q", calls)
	}
	if app.State.Count() != entries {
		t.Fatal("a preview changed the dedup state")
	}

	// The sync does just that, and then there is nothing left to do.
	if result := syncOnce(t, app, photos...); result.Added != got.NewPhotos || result.Skipped != got.Items-got.NewPhotos {
		t.Fatalf("sync = %+v", result)
	}
	calls := library.takeCalls()
	if strings.Count(calls, "download") != 1 || !strings.Contains(calls, "add a2") || !strings.Contains(calls, "add orig") {
		t.Fatalf("calls = %q", calls)
	}
	got, err = app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"})
	if err != nil || got.NewPhotos+got.NewVideos+got.ToAlbum != 0 {
		t.Fatalf("after the sync: %+v, %v", got, err)
	}
}

func TestPreviewOfANewAlbum(t *testing.T) {
	_, _, app := newLibrary(t)
	stubScrape(t, &googlephotos.Album{Title: "Beach", Unreadable: 2, Incomplete: errors.New("page 2 failed"), Photos: []googlephotos.Photo{
		{ID: "a", TakenAt: day(9)}, {ID: "b", TakenAt: day(2), IsVideo: true}, {ID: "c"},
	}}, nil)
	got, err := app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/new"})
	want := &Preview{Title: "Beach", Items: 3, ImmichAlbum: "Beach", NewAlbum: true, NewPhotos: 2, NewVideos: 1,
		NewFrom: "2026-07-02", NewTo: "2026-07-09", Incomplete: "page 2 failed", Unreadable: 2}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
	// Chosen in the Web UI: its name in Immich is shown, not Google's.
	got, err = app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/new", ImmichAlbumID: "al"})
	if err != nil || got.NewAlbum || got.ImmichAlbum != "Trip" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestPreviewOfAPrivateAlbum(t *testing.T) {
	library, _, app := newLibrary(t,
		&libraryAsset{ID: "a1", Name: "IMG_1.jpg", Type: "IMAGE", InAlbum: true},
		&libraryAsset{ID: "a2", Name: "IMG_2.jpg", Type: "IMAGE"})
	app.State.Set("gp_private_a", "a1")
	app.State.Set("gp_private_b", "a2")
	app.State.Set("gp_private_c", "deleted-asset")
	previous := webSourceFor
	t.Cleanup(func() { webSourceFor = previous })
	webSourceFor = func(string) privateimport.WebSource {
		return privateItems{items: []gphotosweb.MediaItem{{Key: "a"}, {Key: "b"}, {Key: "c"}, {Key: "d", IsVideo: true, TakenAt: day(4)}}}
	}
	got, err := app.Preview(context.Background(), config.GooglePhotosConfig{GoogleAlbumKey: "k", AlbumName: "Trip"})
	want := &Preview{Title: "Trip", Items: 4, ImmichAlbum: "Trip", NewVideos: 1, NewFrom: "2026-07-04", NewTo: "2026-07-04", InAlbum: 1, ToAlbum: 1, Deleted: 1}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
	if calls := library.takeCalls(); calls != "read a2" {
		t.Fatalf("calls = %q", calls)
	}
}

// Counting on after a failed read would show everything as new.
func TestPreviewFailsWhenSomethingCannotBeRead(t *testing.T) {
	_, server, app := newLibrary(t)
	stubScrape(t, nil, errors.New("failed to fetch album: 404"))
	if _, err := app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v", err)
	}
	stubScrape(t, &googlephotos.Album{Title: "Trip", Photos: []googlephotos.Photo{{ID: "a"}}}, nil)
	if _, err := app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/x", ImmichAlbumID: "gone"}); err == nil {
		t.Fatal("a missing Immich album is not reported")
	}
	if _, err := app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/x", ImmichAccountID: "nobody"}); err == nil {
		t.Fatal("an unknown import owner is not reported")
	}
	if _, err := app.Preview(context.Background(), config.GooglePhotosConfig{}); err == nil {
		t.Fatal("no album is not reported")
	}
	app.Client = immich.NewClient(server.URL+"/nothing", "k", 1)
	if _, err := app.Preview(context.Background(), config.GooglePhotosConfig{URL: "https://l/x"}); err == nil {
		t.Fatal("unreadable Immich is not reported")
	}
}
