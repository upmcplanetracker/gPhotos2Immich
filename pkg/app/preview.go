package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/redact"
)

// Preview is what a sync of one album would do now. Its numbers add up to Items.
type Preview struct {
	Title string `json:"title"`
	Items int    `json:"items"`

	// ImmichAlbum is the album it goes into; NewAlbum is set when a sync
	// would create it.
	ImmichAlbum string `json:"immichAlbum"`
	NewAlbum    bool   `json:"newAlbum"`

	// NewPhotos and NewVideos would be downloaded.
	NewPhotos int `json:"newPhotos"`
	NewVideos int `json:"newVideos"`
	// NewFrom and NewTo are the first and last day they were taken.
	NewFrom string `json:"newFrom,omitempty"`
	NewTo   string `json:"newTo,omitempty"`

	InAlbum   int `json:"inAlbum"`   // in the Immich album already
	ToAlbum   int `json:"toAlbum"`   // in Immich, would be added to the album
	Deleted   int `json:"deleted"`   // deleted in Immich, stays deleted
	NoDate    int `json:"noDate"`    // left out by strictMetadata
	VideosOff int `json:"videosOff"` // left out by skipVideos

	// Incomplete says why Google's list isn't complete. Unreadable items are
	// not part of Items.
	Incomplete string `json:"incomplete,omitempty"`
	Unreadable int    `json:"unreadable,omitempty"`
}

// addNew counts an item that would be downloaded.
func (p *Preview) addNew(isVideo bool, takenAt time.Time) {
	if isVideo {
		p.NewVideos++
	} else {
		p.NewPhotos++
	}
	if takenAt.IsZero() {
		return
	}
	day := takenAt.Format(time.DateOnly)
	if p.NewFrom == "" || day < p.NewFrom {
		p.NewFrom = day
	}
	if day > p.NewTo {
		p.NewTo = day
	}
}

// Preview reads an album from Google and Immich and tells what a sync of it
// would do. It writes nothing, so the album need not be in the sync list. The
// upload to Google Photos is not covered.
func (a *App) Preview(ctx context.Context, ac config.GooglePhotosConfig) (*Preview, error) {
	if ac.ScheduleKey() == "" {
		return nil, errors.New("the album has no share link")
	}
	if err := a.checkImportOwner(ac); err != nil {
		return nil, err
	}
	cfg := a.Config()
	if cfg == nil {
		cfg = &config.Config{}
	}
	scope := a.scopeFor(ac)

	preview := &Preview{Title: strings.TrimSpace(ac.AlbumName)}
	var shared *googlephotos.Album
	var private []gphotosweb.MediaItem
	var err error
	if ac.IsPrivate() {
		if preview.Title == "" {
			preview.Title = redact.AlbumLabel("", ac.ScheduleKey())
		}
		private, err = webSourceFor(cfg.WebCookiesFileFor(ac.ImmichAccountID)).ListAlbumItems(ctx, ac.GoogleAlbumKey)
		var partial *gphotosweb.PartialListError
		if errors.As(err, &partial) {
			preview.Incomplete = partial.Error()
		} else if err != nil {
			return nil, fmt.Errorf("could not read the Google Photos album: %w", err)
		}
		preview.Items = len(private)
	} else {
		shared, err = scrapeAlbum(ctx, a.GPClient, ac.URL)
		if err != nil {
			return nil, fmt.Errorf("could not read the Google Photos album: %w", err)
		}
		if preview.Title == "" {
			preview.Title = shared.Title
		}
		if shared.Incomplete != nil {
			preview.Incomplete = shared.Incomplete.Error()
		}
		preview.Items = len(shared.Photos)
		preview.Unreadable = shared.Unreadable
	}

	albumID, err := a.previewTarget(ctx, ac, scope, preview)
	if err != nil {
		return nil, err
	}
	inAlbum, err := readAlbumAssets(ctx, albumID, scope.client)
	if err != nil {
		return nil, fmt.Errorf("could not read the Immich album: %w", err)
	}

	var fresh []freshItem
	if shared != nil {
		imported, err := scope.client.SearchAssets(ctx, "gphotos2immich-go")
		if err != nil {
			return nil, fmt.Errorf("could not read what was imported into Immich: %w", err)
		}
		fresh = a.previewShared(cfg, scope, shared.Photos, inAlbum, imported, preview)
	} else {
		fresh = a.previewPrivate(ctx, scope, private, inAlbum, preview)
	}
	originals, err := a.previewOriginals(ctx, cfg, scope, fresh)
	if err != nil {
		return nil, err
	}
	for _, item := range fresh {
		if originals[item.hash] != "" {
			preview.ToAlbum++
			continue
		}
		preview.addNew(item.isVideo, item.takenAt)
	}
	return preview, nil
}

// freshItem is an item that isn't known yet. hash is empty when Immich isn't to
// be asked for the original file.
type freshItem struct {
	isVideo bool
	takenAt time.Time
	hash    string
}

// previewTarget finds the Immich album and returns its ID, "" for a new one.
func (a *App) previewTarget(ctx context.Context, ac config.GooglePhotosConfig, scope accountScope, preview *Preview) (string, error) {
	albums, err := scope.client.GetAlbums(ctx)
	if err != nil {
		return "", fmt.Errorf("could not read the Immich album list: %w", err)
	}
	preview.ImmichAlbum = preview.Title
	if ac.ImmichAlbumID != "" {
		for _, album := range albums {
			if album.Id == ac.ImmichAlbumID {
				preview.ImmichAlbum = album.AlbumName
			}
		}
		return ac.ImmichAlbumID, nil
	}
	found, err := a.findAlbum(ctx, ac, preview.Title, albums, scope, a.Logger)
	if err != nil {
		return "", err
	}
	if found == nil {
		preview.NewAlbum = true
		return "", nil
	}
	preview.ImmichAlbum = found.AlbumName
	return found.Id, nil
}

func (a *App) previewShared(cfg *config.Config, scope accountScope, photos []googlephotos.Photo, inAlbum, imported *immich.AssetIndex, preview *Preview) []freshItem {
	var fresh []freshItem
	for _, p := range photos {
		plan := a.planItem(cfg, scope.namespace, p, inAlbum, imported)
		switch plan.action {
		case itemInAlbum, itemOwnCopy:
			preview.InAlbum++
		case itemInLibrary:
			preview.ToAlbum++
		case itemKnown:
			if inAlbum.IDs[plan.assetID] {
				preview.InAlbum++
			} else {
				preview.ToAlbum++
			}
		case itemDeleted:
			preview.Deleted++
		case itemNoDate:
			preview.NoDate++
		case itemVideoOff:
			preview.VideosOff++
		default:
			item := freshItem{isVideo: p.IsVideo, takenAt: p.TakenAt}
			if plan.state != stateReprocess {
				item.hash = p.FileHash
			}
			fresh = append(fresh, item)
		}
	}
	return fresh
}

// previewLookups bounds how many assets previewPrivate asks Immich for.
const previewLookups = 100

// previewPrivate follows privateimport.Service.Import, which knows an item only
// by its dedup entry: the file has its original name, so no search finds it.
// Whether an asset outside the album still exists takes a request each, so past
// previewLookups it is assumed to.
func (a *App) previewPrivate(ctx context.Context, scope accountScope, items []gphotosweb.MediaItem, inAlbum *immich.AssetIndex, preview *Preview) []freshItem {
	var fresh []freshItem
	lookups := 0
	for _, item := range items {
		known, ok := a.State.Get(scope.namespace + "gp_private_" + item.Key)
		switch {
		case !ok:
			fresh = append(fresh, freshItem{isVideo: item.IsVideo, takenAt: item.TakenAt, hash: item.FileHash})
		case inAlbum.IDs[known]:
			preview.InAlbum++
		default:
			if lookups++; lookups <= previewLookups {
				var gone *immich.HTTPError
				if _, err := scope.client.GetAsset(ctx, known); errors.As(err, &gone) && assetGone(gone) {
					preview.Deleted++
					continue
				}
			}
			preview.ToAlbum++
		}
	}
	return fresh
}

// previewOriginals asks Immich which original files it has, by their hash.
func (a *App) previewOriginals(ctx context.Context, cfg *config.Config, scope accountScope, fresh []freshItem) (map[string]string, error) {
	if !cfg.ReuseExistingFiles {
		return nil, nil
	}
	var hashes []string
	for _, item := range fresh {
		if item.hash != "" {
			hashes = append(hashes, item.hash)
		}
	}
	found, err := scope.client.FindFiles(ctx, hashes)
	if err != nil {
		return nil, fmt.Errorf("could not ask Immich for the original files: %w", err)
	}
	return found, nil
}
