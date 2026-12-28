package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// Since version 3, Immich also lists the albums other users share with you. One
// with the right name got the photos.
func TestAlbumOfAnotherUserIsNotMatchedByName(t *testing.T) {
	const list = `[
		{"id":"theirs","albumName":"Trip","assetCount":7,"albumUsers":[{"role":"owner","user":{"id":"partner"}},{"role":"editor","user":{"id":"me"}}]},
		{"id":"mine","albumName":"trip","assetCount":3,"albumUsers":[{"role":"owner","user":{"id":"me"}}]}
	]`
	down := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me" && !down:
			io.WriteString(w, `{"id":"me","name":"Me"}`)
		case r.URL.Path == "/albums" && r.Method == http.MethodGet:
			io.WriteString(w, list)
		case r.URL.Path == "/albums":
			io.WriteString(w, `{"id":"created","albumName":"Trip"}`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	app := newTestApp(t, server.URL)
	var albums []immich.Album
	if err := json.Unmarshal([]byte(list), &albums); err != nil {
		t.Fatal(err)
	}
	resolve := func(url, name string, scope accountScope, listed ...immich.Album) (string, error) {
		return app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{URL: url}, name, newCycle(app, listed, nil, nil), scope, app.Logger)
	}
	main := accountScope{client: app.Client}
	if id, err := resolve("https://l/1", "Trip", main, albums...); err != nil || id != "mine" {
		t.Errorf("own album: %q, %v", id, err)
	}
	if id, err := resolve("https://l/2", "Trip", main, albums[0]); err != nil || id != "created" {
		t.Errorf("only another user's album: %q, %v", id, err)
	}
	if id, err := resolve("https://l/3", "Trip", main, immich.Album{Id: "old", AlbumName: "Trip"}); err != nil || id != "old" {
		t.Errorf("Immich without owners in the list: %q, %v", id, err)
	}
	// An album that is in use already stays, whoever owns it.
	app.State.Set(albumBindingKey(config.GooglePhotosConfig{URL: "https://l/4"}, main), "theirs")
	if id, err := resolve("https://l/4", "Trip", main, albums...); err != nil || id != "theirs" {
		t.Errorf("album in use: %q, %v", id, err)
	}

	clubs, err := immichAlbumLister{client: app.Client}.Albums(context.Background())
	if err != nil || len(clubs) != 2 || !clubs[0].Foreign || clubs[1].Foreign || clubs[0].Items != 7 {
		t.Errorf("clubs = %+v, %v", clubs, err)
	}

	// Unknown is not "mine": the next run asks again.
	down = true
	if id, err := resolve("https://l/5", "Trip", main, albums...); err == nil {
		t.Errorf("without an answer about the user: %q", id)
	}
}
