// Package privateimport owns the experimental import of private Google Photos
// albums into Immich. It is separate from the public shared-album scraper and
// from the Immich -> Google upload direction.
package privateimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/fsutil"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// WebSource is the part of the Google Photos web client this package needs.
type WebSource interface {
	ListAlbums(ctx context.Context) ([]gphotosweb.Album, error)
	ListAlbumItems(ctx context.Context, albumKey string) ([]gphotosweb.MediaItem, error)
	DownloadMediaToFile(ctx context.Context, mediaKey, destPath string) (gphotosweb.MediaInfo, error)
}

// ImmichTarget is the part of the Immich client this package needs.
type ImmichTarget interface {
	CreateAlbum(ctx context.Context, name string) (*immich.Album, error)
	AddAssetsToAlbum(ctx context.Context, albumID string, assetIDs []string) error
	UploadAssetFromFile(ctx context.Context, path, filename string, createdAt time.Time, description string) (string, bool, error)
}

// State is the persistent dedup store shared with the import direction.
type State interface {
	Get(baseName string) (string, bool)
	Set(baseName, assetID string)
	Save() error
}

// Service imports one private Google Photos album at a time.
type Service struct {
	Web         WebSource
	Immich      ImmichTarget
	State       State
	Logger      *slog.Logger
	StagingRoot string
	// OnUploaded is called for every uploaded item. Immich v3 ignores the
	// description sent with an upload, so the app writes it afterwards, and the
	// time zone of takenAt where Immich finds none in the file.
	OnUploaded func(assetID, description string, takenAt time.Time, duplicate bool)
	// OnKnown is called for every item imported earlier.
	OnKnown func(assetID string, takenAt time.Time)
	// FindFile returns the Immich asset that already holds the original file with
	// this SHA-1, or "" to download the item.
	FindFile func(ctx context.Context, sha1 string) string
}

// Request describes one private import.
type Request struct {
	AlbumKey        string
	AlbumTitle      string
	ImmichAlbumID   string
	ImmichAlbumName string
	// StateNamespace prefixes the dedup keys. Imports into a second Immich
	// account use their own namespace, so an item imported for one user is
	// not skipped for another.
	StateNamespace string
}

// ErrAlreadyRunning is returned when the same album is already being imported
// (for example by the schedule and the Private albums tab at once).
var ErrAlreadyRunning = errors.New("this private album is already being imported")

// saveEvery is how many imported items are written to the dedup state at a
// time, so an interrupted run loses at most this many entries.
const saveEvery = 25

var (
	runningMu sync.Mutex
	running   = map[string]bool{}
)

// claimAlbum marks an album key as being imported. The returned function
// releases it.
func claimAlbum(key string) (func(), bool) {
	runningMu.Lock()
	defer runningMu.Unlock()
	if running[key] {
		return nil, false
	}
	running[key] = true
	return func() {
		runningMu.Lock()
		delete(running, key)
		runningMu.Unlock()
	}, true
}

// Summary reports one private import run.
type Summary struct {
	Album    string
	Total    int
	Imported int
	Skipped  int
	Failed   int
}

// Import downloads every item in the album and adds it to the target Immich
// album. Items already imported by this tool are skipped. An item is recorded
// only after the Immich album add succeeds, so a failed add is retried on the
// next run without losing the item. Recorded items are saved every saveEvery
// items and when the run ends for any reason, including cancellation.
func (s *Service) Import(ctx context.Context, req Request, progress func(Summary)) (summary Summary, err error) {
	summary = Summary{Album: req.AlbumTitle}
	if s.Web == nil || s.Immich == nil || s.State == nil {
		return summary, fmt.Errorf("private import is not configured")
	}
	albumKey := strings.TrimSpace(req.AlbumKey)
	if albumKey == "" {
		return summary, fmt.Errorf("album key is required")
	}
	release, ok := claimAlbum(req.StateNamespace + albumKey)
	if !ok {
		return summary, ErrAlreadyRunning
	}
	defer release()
	defer func() {
		// Runs on every return, including a cancelled context, so the items
		// imported so far are not downloaded and uploaded again next time.
		if saveErr := s.State.Save(); saveErr != nil && err == nil {
			err = fmt.Errorf("save import state: %w", saveErr)
		}
	}()
	logger := s.Logger
	if logger == nil {
		logger = slog.Default()
	}

	albumID := strings.TrimSpace(req.ImmichAlbumID)
	if albumID == "" {
		name := strings.TrimSpace(req.ImmichAlbumName)
		if name == "" {
			name = strings.TrimSpace(req.AlbumTitle)
		}
		if name == "" {
			name = "Google Photos import"
		}
		album, err := s.Immich.CreateAlbum(ctx, name)
		if err != nil {
			return summary, fmt.Errorf("create Immich album: %w", err)
		}
		albumID = album.Id
	}

	items, err := s.Web.ListAlbumItems(ctx, albumKey)
	var partial *gphotosweb.PartialListError
	if errors.As(err, &partial) {
		// Import what could be read, and still report the run as failed.
		defer func() {
			if err == nil {
				err = partial
			}
		}()
	} else if err != nil {
		return summary, fmt.Errorf("list Google Photos album: %w", err)
	}
	summary.Total = len(items)
	if progress != nil {
		progress(summary)
	}

	albumDir := filepath.Join(s.StagingRoot, "private-"+sanitize(req.StateNamespace+albumKey))
	// Files left by a killed run are removed first.
	if err := fsutil.ResetDir(albumDir, 0755); err != nil {
		return summary, fmt.Errorf("create staging directory: %w", err)
	}
	defer os.RemoveAll(albumDir)
	sinceSave := 0

	// Items imported earlier may be missing from this Immich album: it can be
	// new, recreated, or a second album with the same photos. Adding is
	// idempotent, and skipping them silently left the album incomplete.
	var known []string
	for _, item := range items {
		if assetID, ok := s.State.Get(req.StateNamespace + "gp_private_" + item.Key); ok && assetID != "" {
			known = append(known, assetID)
			if s.OnKnown != nil {
				s.OnKnown(assetID, item.TakenAt)
			}
		}
	}
	if len(known) > 0 {
		err := s.Immich.AddAssetsToAlbum(ctx, albumID, known)
		var refused *immich.AlbumAddError
		if errors.As(err, &refused) {
			logger.Info("Some items imported earlier are no longer available in Immich and stay skipped", "items", len(refused.Failed))
		} else if err != nil {
			return summary, fmt.Errorf("add previously imported items to the Immich album: %w", err)
		}
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		stateKey := req.StateNamespace + "gp_private_" + item.Key
		if _, ok := s.State.Get(stateKey); ok {
			summary.Skipped++
			if progress != nil {
				progress(summary)
			}
			continue
		}

		if existing := s.existingFile(ctx, item); existing != "" {
			if err := s.Immich.AddAssetsToAlbum(ctx, albumID, []string{existing}); err != nil {
				logger.Warn("Could not add an original that is already in Immich to the album", "media_key", item.Key, "error", err)
				summary.Failed++
			} else {
				s.State.Set(stateKey, existing)
				summary.Skipped++
			}
			if progress != nil {
				progress(summary)
			}
			continue
		}

		downloadPath := filepath.Join(albumDir, sanitize(item.Key)+".download")
		info, err := s.Web.DownloadMediaToFile(ctx, item.Key, downloadPath)
		if err != nil {
			logger.Warn("Could not download private Google Photos item", "media_key", item.Key, "error", err)
			summary.Failed++
			if progress != nil {
				progress(summary)
			}
			continue
		}
		filename := filepath.Base(info.Filename)
		if filename == "." || filename == "" || filename == string(filepath.Separator) {
			filename = item.Key + ".jpg"
		}
		if item.IsVideo && filename == item.Key+".jpg" {
			filename = item.Key + ".mp4"
		}
		createdAt := info.TakenAt
		if createdAt.IsZero() {
			createdAt = item.TakenAt
		}
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		description := info.Description
		if description == "" {
			title := strings.TrimSpace(req.AlbumTitle)
			if title == "" {
				title = "Google Photos"
			}
			description = "Imported from Google Photos album: " + title
		}

		assetID, duplicate, err := s.Immich.UploadAssetFromFile(ctx, downloadPath, filename, createdAt, description)
		if err != nil {
			logger.Warn("Could not upload private Google Photos item to Immich", "media_key", item.Key, "error", err)
			_ = os.Remove(downloadPath)
			summary.Failed++
			if progress != nil {
				progress(summary)
			}
			continue
		}
		// Before the album add: when that fails, the next run gets "duplicate" for
		// this file and a duplicate keeps its description.
		if s.OnUploaded != nil {
			s.OnUploaded(assetID, description, createdAt, duplicate)
		}
		if err := s.Immich.AddAssetsToAlbum(ctx, albumID, []string{assetID}); err != nil {
			logger.Warn("Could not add private import to Immich album", "media_key", item.Key, "error", err)
			_ = os.Remove(downloadPath)
			summary.Failed++
			if progress != nil {
				progress(summary)
			}
			continue
		}
		s.State.Set(stateKey, assetID)
		_ = os.Remove(downloadPath)
		summary.Imported++
		if progress != nil {
			progress(summary)
		}
		if sinceSave++; sinceSave >= saveEvery {
			sinceSave = 0
			if saveErr := s.State.Save(); saveErr != nil {
				logger.Warn("Could not save the import state; it is retried at the end of the run", "error", saveErr)
			}
		}
	}
	return summary, nil
}

func (s *Service) existingFile(ctx context.Context, item gphotosweb.MediaItem) string {
	if s.FindFile == nil || item.FileHash == "" {
		return ""
	}
	return s.FindFile(ctx, item.FileHash)
}

// ListAlbums returns private albums only. Shared albums belong to the public
// scraper and the normal import flow.
func (s *Service) ListAlbums(ctx context.Context) ([]gphotosweb.Album, error) {
	if s.Web == nil {
		return nil, fmt.Errorf("private import is not configured")
	}
	albums, err := s.Web.ListAlbums(ctx)
	if err != nil {
		return nil, err
	}
	private := make([]gphotosweb.Album, 0, len(albums))
	for _, album := range albums {
		if !album.Shared {
			private = append(private, album)
		}
	}
	return private, nil
}

func sanitize(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "item"
	}
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_", "..", "_").Replace(value)
}
