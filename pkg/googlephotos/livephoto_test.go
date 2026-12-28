package googlephotos

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"
)

// Google removes Apple's markers from some Live Photo videos. Taken for a
// standalone video, the clip was imported and the photo lost.
func TestLivePhotoWithoutMarkersKeepsThePhoto(t *testing.T) {
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/item=dv" {
			w.Header().Set("Content-Type", "video/quicktime")
			w.Write(videoPayload("qt  "))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(fakeJPEG())
	}))
	photo := Photo{ID: "a", URL: "http://test/item", IsPhoto: true}
	media, err := DownloadItemMedia(context.Background(), client, photo, "")
	if err != nil || media.Kind != "live" || !bytes.Equal(media.Data, fakeJPEG()) || len(media.VideoData) == 0 || media.VideoExt != ".mov" {
		t.Fatalf("kind = %q, %d + %d bytes, ext %q, err = %v", media.Kind, len(media.Data), len(media.VideoData), media.VideoExt, err)
	}
	// Album data without a media type: only the bytes can tell, as before.
	photo.IsPhoto = false
	if media, err = DownloadItemMedia(context.Background(), client, photo, ""); err != nil || media.Kind != "video" {
		t.Fatalf("kind = %q, err = %v", media.Kind, err)
	}
}

func TestMediaTypeAndTimeZoneOfItems(t *testing.T) {
	items := parsePhotoItems(parseRawItems(t, `[
		["v",["url",1,1],1654019272000,"x",14400000,1784785332472,{"76647426":[1,null,1080,1920,null,4,134]}],
		["p",["url",1,1],1788523856669,"x",-18000000,1788528482978,{"146008172":[null,2054]}],
		["old",["url",1,1],-315619200000,"x",3600000,1788528482978,{"15":1}],
		["plain",["url",1,1],1788523856669,"x",0,1788528482978]
	]`), nil)
	if len(items) != 4 {
		t.Fatalf("items = %+v", items)
	}
	for i, want := range []struct {
		video, photo bool
		offset       int
	}{{true, false, 14400}, {false, true, -18000}, {false, true, 3600}, {false, false, 0}} {
		_, offset := items[i].TakenAt.Zone()
		if items[i].IsVideo != want.video || items[i].IsPhoto != want.photo || offset != want.offset {
			t.Errorf("%s: %+v, offset %d", items[i].ID, items[i], offset)
		}
	}
	if !items[1].TakenAt.Equal(time.UnixMilli(1788523856669)) {
		t.Errorf("the zone changed the instant: %v", items[1].TakenAt)
	}
}

func TestQuickTimeWithoutFtyp(t *testing.T) {
	for data, want := range map[string]bool{
		"\x00\x00\x00\x08wide\x00\x00\x00\x00": true,
		"\x00\x00\x00\x01mdat\x00\x00\x00\x00": true,
		"\x00\x00\x00\x02moov\x00\x00\x00\x00": false,
		"\x00\x00\x00\x08abcd\x00\x00\x00\x00": false,
		"wide":                                 false,
	} {
		if got := isVideoMagicBytes([]byte(data)); got != want {
			t.Errorf("%q: %v", data, got)
		}
	}
}
