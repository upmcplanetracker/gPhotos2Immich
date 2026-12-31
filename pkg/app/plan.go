package app

import (
	"strings"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// itemAction is what a sync does with an album item.
type itemAction int

const (
	itemDownload  itemAction = iota // not in Immich as far as known
	itemInAlbum                     // in the Immich album
	itemOwnCopy                     // the user's own copy is in the album
	itemInLibrary                   // in Immich, goes into the album
	itemKnown                       // imported earlier under another name, goes into the album
	itemDeleted                     // imported earlier, then deleted in Immich
	itemNoDate                      // strictMetadata, and Google has no date
	itemVideoOff                    // skipVideos
)

// itemPlan is the decision on one item. assetID is its Immich asset, if any;
// state is what the dedup state says about it, when it was asked.
type itemPlan struct {
	action  itemAction
	assetID string
	state   stateAction
}

// itemPrefix starts the file name of everything imported from a shared album.
const itemPrefix = "gp_"

// itemBaseName is the file name, without extension, an item gets in Immich.
func itemBaseName(p googlephotos.Photo) string {
	return itemPrefix + strings.NewReplacer("/", "_", ":", "_").Replace(p.ID)
}

// planItem decides what happens to an item, without changing or requesting
// anything. The sync acts on it and the preview counts it, so they agree.
func (a *App) planItem(cfg *config.Config, namespace string, p googlephotos.Photo, albumAssets, globalAssets *immich.AssetIndex) itemPlan {
	baseName := itemBaseName(p)
	stateKey := namespace + baseName

	// Album-level dedup: the album is fetched fresh from Immich, so a hit here
	// is authoritative even when the persistent state is stale.
	if assetID, ok := findIndexedAsset(albumAssets, baseName, p.IsVideo); ok {
		return itemPlan{action: itemInAlbum, assetID: assetID}
	}

	// Global dedup: assets uploaded by this tool, including compressed
	// replacements whose filename carries a ".cmp" marker.
	if assetID, ok := findIndexedAsset(globalAssets, baseName, p.IsVideo); ok {
		return itemPlan{action: itemInLibrary, assetID: assetID}
	}

	// The user's own copy of a photo, which has its own file name. It is not in
	// the global index, so below it would count as deleted, and with
	// dedupMode=repair it would be downloaded again by every sync.
	if known, ok := a.State.Get(stateKey); ok && globalAssets != nil && !globalAssets.IDs[known] &&
		albumAssets.HasType(known, p.IsVideo) {
		return itemPlan{action: itemOwnCopy, assetID: known}
	}

	// Persistent local state catches assets uploaded under a different
	// deviceId/filename. It is verified when the global index is available, so
	// deletions and compressed replacements are handled correctly.
	assetID, state := a.resolveStateAsset(stateKey, baseName, p.IsVideo, globalAssets)
	plan := itemPlan{assetID: assetID, state: state}
	switch {
	case state == stateUse:
		plan.action = itemKnown
	case state == stateSkip:
		plan.action = itemDeleted
	case cfg.StrictMetadata && p.TakenAt.IsZero():
		plan.action = itemNoDate
	case cfg.SkipVideos && p.IsVideo:
		plan.action = itemVideoOff
	}
	return plan
}
