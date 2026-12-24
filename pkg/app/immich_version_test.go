package app

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"warreth.dev/gphotos2immich/pkg/immich"
)

// The version and the API are logged once, and again after an update; the note
// is only for versions before 4.
func TestImmichVersionIsLogged(t *testing.T) {
	var answer atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body := answer.Load().(string); body != "" {
			w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	app := newTestApp(t, server.URL)
	var log bytes.Buffer
	app.Logger = slog.New(slog.NewTextHandler(&log, nil))
	for _, step := range []struct {
		answer string
		want   []string
		absent string
	}{
		{"", []string{"level=WARN", "Could not read Immich's version"}, "api="},
		{"", nil, "level"},
		{`{"major":3,"minor":1,"patch":0}`, []string{"version=3.1.0", "old (before 3.2", "consider updating"}, "WARN"},
		{`{"major":3,"minor":1,"patch":0}`, nil, "level"},
		{`{"major":3,"minor":4,"patch":3}`, []string{"version=3.4.3", "new (3.2 and later", "consider updating"}, "WARN"},
		{"", nil, "level"},
		{`{"major":4,"minor":0,"patch":1}`, []string{"version=4.0.1", "new (3.2 and later"}, "consider updating"},
	} {
		log.Reset()
		answer.Store(step.answer)
		app.logImmichVersion(context.Background())
		for _, want := range step.want {
			if !strings.Contains(log.String(), want) {
				t.Errorf("answer %q: log %q lacks %q", step.answer, log.String(), want)
			}
		}
		if strings.Contains(log.String(), step.absent) {
			t.Errorf("answer %q: log %q has %q", step.answer, log.String(), step.absent)
		}
	}
}

// In maintenance mode Immich answers 404 to everything. The description must
// stay queued.
func TestDescriptionSurvivesMaintenanceMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"message":"Cannot ` + r.Method + ` ` + r.URL.Path + `","statusCode":404}`))
	}))
	defer server.Close()
	app := newTestApp(t, server.URL)
	if app.applyDescriptionUpdate(context.Background(), descriptionUpdate{assetID: "a", description: "d", force: true}) {
		t.Fatal("the update was dropped")
	}
	gone := &immich.HTTPError{StatusCode: http.StatusNotFound, Body: `{"message":"Asset not found"}`}
	if !assetGone(gone) {
		t.Fatal("a deleted asset is gone")
	}
}
