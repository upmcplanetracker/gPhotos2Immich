package immich

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// answerVersion answers GET server/version; "" stands for a server or proxy that
// doesn't tell.
func answerVersion(w http.ResponseWriter, r *http.Request, version string) bool {
	if !strings.HasSuffix(r.URL.Path, "/server/version") {
		return false
	}
	var v Version
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &v.Major, &v.Minor, &v.Patch); err != nil {
		http.Error(w, "no such page", http.StatusNotFound)
		return true
	}
	fmt.Fprintf(w, `{"major":%d,"minor":%d,"patch":%d,"prerelease":null}`, v.Major, v.Minor, v.Patch)
	return true
}

// fakeImmich answers searches and updates like the given version. From 5 on it
// knows only the new API. Search fields it doesn't know are ignored without an
// error, as Immich does.
type fakeImmich struct {
	version  atomic.Value // the real version
	reported string       // what server/version says
	page     int          // assets per page
	log      []string
}

type fakeAsset struct {
	id, name string
	inAlbum  bool
	trashed  bool
}

var fakeLibrary = []fakeAsset{
	{"1", "gp_1.jpg", true, false}, {"2", "gp_2.jpg", true, false}, {"3", "gp_3.jpg", true, false},
	{"t", "gp_t.jpg", true, true}, {"o", "holiday.jpg", false, false},
}

func (f *fakeImmich) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if answerVersion(w, r, f.reported) {
		return
	}
	var version Version
	fmt.Sscanf(f.version.Load().(string), "%d.%d", &version.Major, &version.Minor)
	if r.Method == http.MethodPut || r.Method == http.MethodPatch {
		f.log = append(f.log, r.Method)
		if (r.Method == http.MethodPut && version.AtLeast(5, 0)) || (r.Method == http.MethodPatch && !version.AtLeast(3, 0)) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"message":"Cannot %s %s","error":"Not Found","statusCode":404}`, r.Method, r.URL.Path)
		}
		return
	}
	if r.Method == http.MethodGet {
		fmt.Fprint(w, `{"id":"al"}`)
		return
	}
	var body struct {
		Filter *struct {
			AlbumIds         *struct{ Any []string }
			TrashedAt        map[string]any
			OriginalFileName *struct{ StartsWith string }
		}
		Cursor   string
		AlbumIds []string
		Page     int
	}
	json.NewDecoder(r.Body).Decode(&body)
	structured := body.Filter != nil && version.AtLeast(3, 2)
	if structured && (body.AlbumIds != nil || body.Page != 0) {
		http.Error(w, `{"message":["cannot be combined"]}`, http.StatusBadRequest)
		return
	}
	f.log = append(f.log, map[bool]string{true: "filter", false: "flat"}[structured])
	offset := 0
	if structured {
		fmt.Sscanf(body.Cursor, "c%d", &offset)
	} else if body.Page > 0 && !version.AtLeast(5, 0) {
		offset = (body.Page - 1) * f.page
	}
	var found []string
	for _, asset := range fakeLibrary {
		inAlbum, withTrash, prefix := false, false, ""
		if structured {
			inAlbum = body.Filter.AlbumIds != nil
			_, onlyKept := body.Filter.TrashedAt["eq"]
			withTrash = !onlyKept
			if body.Filter.OriginalFileName != nil {
				prefix = body.Filter.OriginalFileName.StartsWith
			}
		} else {
			inAlbum = body.AlbumIds != nil && !version.AtLeast(5, 0)
		}
		if (inAlbum && !asset.inAlbum) || (asset.trashed && !withTrash) || !strings.HasPrefix(asset.name, prefix) {
			continue
		}
		found = append(found, fmt.Sprintf(`{"id":%q,"originalFileName":%q,"type":"IMAGE"}`, asset.id, asset.name))
	}
	end := min(offset+f.page, len(found))
	page, cursor := "null", "null"
	if end < len(found) {
		if structured {
			cursor = fmt.Sprintf(`"c%d"`, end)
		} else if !version.AtLeast(5, 0) {
			page = fmt.Sprintf(`"%d"`, end/f.page+1)
		}
	}
	answer := fmt.Sprintf(`{"assets":{"items":[%s]`, strings.Join(found[offset:end], ","))
	if !version.AtLeast(5, 0) {
		answer += `,"nextPage":` + page
	}
	if version.AtLeast(3, 2) {
		answer += `,"nextCursor":` + cursor
	}
	fmt.Fprint(w, answer+"}}")
}

func fakeServer(t *testing.T, version, reported string) (*fakeImmich, *Client) {
	fake := &fakeImmich{reported: reported, page: 2}
	fake.version.Store(version)
	return fake, serve(t, fake.ServeHTTP)
}

func albumIDs(t *testing.T, c *Client) []string {
	t.Helper()
	album, err := c.GetAlbum(context.Background(), "al")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, asset := range album.Assets {
		ids = append(ids, asset.Id)
	}
	return ids
}

func TestVersionAPI(t *testing.T) {
	for version, want := range map[Version]API{
		{2, 7, 5}: APIOld, {3, 0, 0}: APIOld, {3, 1, 9}: APIOld,
		{3, 2, 0}: APINew, {3, 10, 0}: APINew, {4, 0, 0}: APINew, {5, 0, 0}: APINew,
	} {
		if got := version.API(); got != want {
			t.Errorf("%s: API = %v, want %v", version, got, want)
		}
	}
}

// Every version gives the same album and the same writes, with the calls that fit
// it, and also when the version can't be read or is wrong.
func TestEveryVersionGivesTheSame(t *testing.T) {
	for _, version := range []string{"2.7.5", "3.1.0", "3.2.0", "3.4.3", "4.0.1", "5.0.0"} {
		for _, reported := range []string{version, "", "3.1.0", "4.0.0"} {
			t.Run(version+" reported as "+reported, func(t *testing.T) {
				fake, c := fakeServer(t, version, reported)
				if ids := albumIDs(t, c); !reflect.DeepEqual(ids, []string{"1", "2", "3"}) {
					t.Errorf("album = %v", ids)
				}
				index, err := c.SearchAssets(context.Background(), "dev")
				if err != nil || index.Truncated || !index.IDs["1"] || !index.IDs["2"] || !index.IDs["3"] {
					t.Errorf("index = %+v, err = %v", index, err)
				}
				if err := c.UpdateAssetDescription(context.Background(), "1", "text"); err != nil {
					t.Error(err)
				}
				if err := c.LinkLivePhotoToAsset(context.Background(), "1", "2"); err != nil {
					t.Error(err)
				}
				if reported != version {
					return
				}
				search, method := "filter", http.MethodPatch
				if version < "3.2" {
					search, method = "flat", http.MethodPut
				}
				for _, call := range fake.log {
					if call != search && call != method {
						t.Errorf("calls = %v, want only %s and %s", fake.log, search, method)
						break
					}
				}
			})
		}
	}
}

// An Immich update while the app runs is noticed by the answers alone.
func TestUpdateWhileRunning(t *testing.T) {
	fake, c := fakeServer(t, "3.1.0", "3.1.0")
	albumIDs(t, c)
	fake.version.Store("5.0.0")
	if ids := albumIDs(t, c); len(ids) != 3 {
		t.Fatalf("album = %v", ids)
	}
	if c.server().api != APINew {
		t.Fatal("the new API was not remembered")
	}
}

// Once a method was refused the other one goes first.
func TestRefusedMethodIsRemembered(t *testing.T) {
	var methods []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if answerVersion(w, r, "4.0.1") {
			return
		}
		methods = append(methods, r.Method)
		if r.Method == http.MethodPatch {
			http.Error(w, "<h1>403 Forbidden</h1>", http.StatusForbidden)
		}
	})
	for range 2 {
		if err := c.UpdateAssetDescription(context.Background(), "1", "text"); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(methods, []string{"PATCH", "PUT", "PUT"}) {
		t.Fatalf("methods = %v", methods)
	}
}

func TestMissingPermissionIsNotTriedAgain(t *testing.T) {
	requests := 0
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if answerVersion(w, r, "4.0.1") {
			return
		}
		requests++
		http.Error(w, `{"message":"Missing required permission: asset.update"}`, http.StatusForbidden)
	})
	if err := c.UpdateAssetDescription(context.Background(), "1", "text"); err == nil || requests != 1 {
		t.Fatalf("err = %v, requests = %d", err, requests)
	}
}

func TestVersionIsReadOncePerServer(t *testing.T) {
	var reads atomic.Int32
	for _, version := range []string{"4.0.1", ""} {
		reads.Store(0)
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if answerVersion(w, r, version) {
				reads.Add(1)
			}
		})
		for range 3 {
			_ = NewClient(c.APIURL, "other-key", 1).UpdateAssetDescription(context.Background(), "1", "text")
		}
		if reads.Load() != 1 {
			t.Errorf("version %q was read %d times", version, reads.Load())
		}
	}
}

func TestUnserved(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
		want   bool
	}{
		{404, `{"message":"Cannot PUT /api/assets/1","statusCode":404}`, true},
		{404, "404 page not found", true},
		{404, "", true},
		{404, `{"message":"Asset not found"}`, false},
		{400, `{"message":"Not found or no asset.update access"}`, false},
		{502, "bad gateway", false},
	} {
		if got := (&HTTPError{StatusCode: tt.status, Body: tt.body}).Unserved(); got != tt.want {
			t.Errorf("%d %s: Unserved = %v", tt.status, tt.body, got)
		}
	}
}
