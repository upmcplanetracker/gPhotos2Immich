package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A file that names no time zone is shown at its UTC time. Google's offset puts
// that right, and nothing else is changed.
func TestTimeZoneOfNewImports(t *testing.T) {
	newYork := time.FixedZone("", -5*3600)
	taken := time.Date(2026, 12, 24, 20, 0, 5, 0, newYork) // 01:00:05 UTC on the 25th
	for name, tt := range map[string]struct {
		zone, shown string
		takenAt     time.Time
		duplicate   bool
		refuse      bool
		want        string
	}{
		"video in UTC":            {"UTC", "2026-12-25T01:00:05.000Z", taken, false, false, "2026-12-24T20:00:05-05:00"},
		"no zone, end of video":   {"", "2026-12-25T01:00:40.000Z", taken, false, false, "2026-12-24T20:00:05-05:00"},
		"photo at its local time": {"", "2026-12-24T20:00:05.000Z", taken, false, false, ""},
		"file has its own zone":   {"UTC+1", "2026-12-25T01:00:05.000Z", taken, false, false, ""},
		"other date in the file":  {"", "2001-01-01T00:00:00.000Z", taken, false, false, ""},
		"Google knows no zone":    {"UTC", "2026-12-25T01:00:05.000Z", taken.UTC(), false, false, ""},
		"already in Immich":       {"UTC", "2026-12-25T01:00:05.000Z", taken, true, false, ""},
		"Immich refuses the date": {"UTC", "2026-12-25T01:00:05.000Z", taken, false, true, ""},
		"Immich sends no date":    {"UTC", "", taken, false, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var last map[string]string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprintf(w, `{"id":"a","hasMetadata":true,"localDateTime":%q,"exifInfo":{"timeZone":%q}}`, tt.shown, tt.zone)
					return
				}
				body, _ := io.ReadAll(r.Body)
				update := map[string]string{}
				_ = json.Unmarshal(body, &update)
				if tt.refuse && update["dateTimeOriginal"] != "" {
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"message":["dateTimeOriginal is invalid"]}`)
					return
				}
				last = update
				io.WriteString(w, `{}`)
			}))
			defer server.Close()
			app := newTestApp(t, server.URL)
			app.Cfg.UpdateExistingMetadata = true
			app.queueUploadDescription("", "a", "text", tt.takenAt, tt.duplicate)
			app.enqueueDescriptions(app.pending.list()) // as after a restart
			<-app.descriptionCh
			if !app.applyDescriptionUpdate(context.Background(), <-app.descriptionCh) {
				t.Fatal("the update was not finished")
			}
			if last["description"] != "text" || last["dateTimeOriginal"] != tt.want {
				t.Fatalf("sent %v, want date %q", last, tt.want)
			}
		})
	}
}
