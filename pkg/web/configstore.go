package web

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"warreth.dev/gphotos2immich/pkg/config"
)

// configFileMu serializes every writer of config.json: the settings form, the
// album picker and album discovery. Without it a discovery scan could write
// between the form's read and write and lose the form's change, or the reverse.
var configFileMu sync.Mutex

// AddAlbumsToConfig appends album entries to the config file at path and
// returns the entries that were actually added. An entry is skipped when the
// file already has an album with the same Google album key or schedule key, so
// repeated picker clicks and discovery scans are idempotent. Fields in the file
// that the typed config does not know are preserved.
func AddAlbumsToConfig(path string, albums []config.GooglePhotosConfig) ([]config.GooglePhotosConfig, error) {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	content, err := readConfigFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	doc := map[string]interface{}{}
	var current config.Config
	if len(content) > 0 {
		if err := json.Unmarshal(content, &doc); err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := json.Unmarshal(content, &current); err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
	}

	if doc == nil { // the file holds "null"
		doc = map[string]interface{}{}
	}

	merged := append([]config.GooglePhotosConfig(nil), current.GooglePhotos...)
	var added []config.GooglePhotosConfig
	for _, album := range albums {
		if config.AlbumListContains(merged, album) {
			continue
		}
		merged = append(merged, album)
		added = append(added, album)
	}
	if len(added) == 0 {
		return nil, nil
	}

	doc["googlePhotos"] = merged
	out, err := json.MarshalIndent(doc, "", "    ")
	if err != nil {
		return nil, err
	}
	var check config.Config
	if err := json.Unmarshal(out, &check); err != nil {
		return nil, err
	}
	if err := check.ValidateSettings(); err != nil {
		return nil, err
	}
	if err := writeConfigFile(path, out); err != nil {
		return nil, err
	}
	return added, nil
}

// mergeAlbumList returns the album list the settings form submitted, plus any
// on-disk album that was added by the picker or discovery after the page was
// loaded. Such albums carry a Google album key; the form lists the keys of the
// rows the user deleted in removedAlbumKeys, so only those are dropped. Rows
// without a key keep the previous behavior: the submitted list wins.
func mergeAlbumList(onDisk, submitted []config.GooglePhotosConfig, removed []string) []config.GooglePhotosConfig {
	removedSet := make(map[string]bool, len(removed))
	for _, key := range removed {
		if key = strings.TrimSpace(key); key != "" {
			removedSet[strings.ToLower(key)] = true
		}
	}
	out := append([]config.GooglePhotosConfig{}, submitted...)
	for _, album := range onDisk {
		key := strings.TrimSpace(album.GoogleAlbumKey)
		if key == "" || removedSet[strings.ToLower(key)] {
			continue
		}
		if config.AlbumListContains(out, album) {
			continue
		}
		out = append(out, album)
	}
	return out
}
