package gphotosweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/stall"
)

// refusedRPC is how batchexecute reports a failed call: no data, and a
// google.rpc status code at index 5.
func refusedRPC(id string, code int) string {
	line, _ := json.Marshal([]any{[]any{"wrb.fr", id, nil, nil, nil, []any{code}, "generic"}})
	return ")]}'\n\n1\n" + string(line) + "\n"
}

// A refused album add must not count as done: the item is then recorded as
// added and never retried.
func TestAddItemsReportsRefusedCall(t *testing.T) {
	for code, wantSession := range map[int]bool{7: false, 16: true} {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, refusedRPC("E1Cajb", code))
		})
		err := client.AddItems(context.Background(), "ALBUM", false, []string{"m1"})
		if err == nil || errors.Is(err, ErrNoSession) != wantSession {
			t.Errorf("status %d: err = %v", code, err)
		}
	}
}

func TestShortenedListingsAreErrors(t *testing.T) {
	album := []any{"AF1QipA", []any{}}
	for name, data := range map[string]any{
		"null":            nil,
		"empty response":  []any{},
		"unknown entries": []any{[]any{"x"}, nil},
		"bad page token":  []any{[]any{album}, 5},
	} {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, rpcBody("Z5xsfc", data)) })
		if albums, err := client.ListAlbums(context.Background()); err == nil {
			t.Errorf("albums, %s: %v, want an error", name, albums)
		}
	}
	item := []any{"m1", []any{}, 1700000000000}
	for name, data := range map[string]any{
		"null":           nil,
		"no item list":   []any{"meta"},
		"bad page token": []any{"meta", []any{item}, 5},
	} {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, rpcBody("snAcKc", data)) })
		if items, err := client.ListAlbumItems(context.Background(), "A"); err == nil {
			t.Errorf("items, %s: %v, want an error", name, items)
		}
	}
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rpcBody("snAcKc", []any{"meta", []any{item, "x"}, nil}))
	})
	items, err := client.ListAlbumItems(context.Background(), "A")
	var partial *PartialListError
	if !errors.As(err, &partial) || partial.Unreadable != 1 || len(items) != 1 {
		t.Errorf("items = %v err = %v", items, err)
	}
}

func TestDownloadMediaToFileRejectsEmptyAndStalled(t *testing.T) {
	old := transferIdle
	transferIdle = 200 * time.Millisecond
	defer func() { transferIdle = old }()
	release := make(chan struct{})
	path := "/empty"
	var server *httptest.Server
	client, server := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/empty":
		case "/stalled":
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-release
		default:
			fmt.Fprint(w, rpcBatchBody(
				map[string]any{"id": "fDcn4b", "data": []any{[]any{nil, nil, "a.jpg", 1}}},
				map[string]any{"id": "VrseUb", "data": []any{nil, server.URL + path}},
			))
		}
	})
	defer close(release)
	dest := filepath.Join(t.TempDir(), "a.download")
	if _, err := client.DownloadMediaToFile(context.Background(), "m", dest); err == nil {
		t.Error("an empty file must be an error")
	}
	path = "/stalled"
	if _, err := client.DownloadMediaToFile(context.Background(), "m", dest); !errors.Is(err, stall.ErrStalled) {
		t.Errorf("err = %v", err)
	}
	if left, _ := os.ReadDir(filepath.Dir(dest)); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}
}

func TestGetMediaInfoNeedsBothAnswers(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		line, _ := json.Marshal([]any{
			[]any{"wrb.fr", "fDcn4b", nil, nil, nil, []any{8}, "generic"},
			[]any{"wrb.fr", "VrseUb", `[null,"https://x/y"]`, nil, nil, nil, "generic"},
		})
		fmt.Fprintf(w, ")]}'\n\n1\n%s\n", line)
	})
	if info, err := client.GetMediaInfo(context.Background(), "m"); err == nil {
		t.Fatalf("info = %+v, want an error instead of a made-up name and date", info)
	}
}
