package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
)

// previewTimeout bounds a preview: a large album takes many requests to read.
const previewTimeout = 5 * time.Minute

// PreviewFunc tells what a sync of an album would do. ready is false when no app
// is running, for example before Immich is set up.
type PreviewFunc func(ctx context.Context, album config.GooglePhotosConfig) (result any, ready bool, err error)

// previewHook connects the handler to the running app.
type previewHook struct {
	mu      sync.Mutex
	run     PreviewFunc
	running sync.Mutex
}

// SetPreview connects the preview endpoint to the running app.
func (s *Server) SetPreview(run PreviewFunc) {
	s.preview.mu.Lock()
	defer s.preview.mu.Unlock()
	s.preview.run = run
}

// handlePreview answers what a sync of the album in the body would do. The album
// has the fields of a sync-list entry and need not be in the list.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var album config.GooglePhotosConfig
	if err := json.NewDecoder(r.Body).Decode(&album); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body"})
		return
	}
	album.URL = strings.TrimSpace(album.URL)
	if album.ScheduleKey() == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url or googleAlbumKey is required"})
		return
	}
	s.preview.mu.Lock()
	run := s.preview.run
	s.preview.mu.Unlock()
	if run == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gPhotos2Immich is not connected to Immich yet"})
		return
	}
	if !s.preview.running.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another preview is running"})
		return
	}
	defer s.preview.running.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), previewTimeout)
	defer cancel()
	result, ready, err := run(ctx, album)
	switch {
	case !ready:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gPhotos2Immich is not connected to Immich yet"})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, result)
	}
}
