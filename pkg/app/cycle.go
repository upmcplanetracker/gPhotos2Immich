package app

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/immich"
)

// accountScope is the Immich account an album imports into: the client that
// owns every call for that album, and the namespace that keeps the account's
// dedup entries apart from other accounts'. The primary connection has the
// empty namespace, which keeps existing state files valid.
type accountScope struct {
	client    *immich.Client
	namespace string
}

// scopeFor returns the Immich account an album imports into. Albums without an
// account mapping, with an unknown mapping, with a keyless mapping, or with a
// mapping whose key is the primary key use the primary client.
func (a *App) scopeFor(ac config.GooglePhotosConfig) accountScope {
	client := a.immichClientFor(ac)
	if client == nil || client == a.Client {
		return accountScope{client: a.Client}
	}
	if a.Client != nil && client.APIKey == a.Client.APIKey {
		return accountScope{client: a.Client}
	}
	return accountScope{client: client, namespace: accountNamespace(a.Config(), ac.ImmichAccountID)}
}

// accountNamespace is the dedup-state prefix for an account mapping. It uses
// the Immich user ID when known, because that is what owns the assets.
func accountNamespace(cfg *config.Config, wanted string) string {
	wanted = strings.TrimSpace(wanted)
	if cfg != nil {
		for _, acc := range cfg.Accounts {
			if !strings.EqualFold(strings.TrimSpace(acc.ID), wanted) &&
				!strings.EqualFold(strings.TrimSpace(acc.ImmichUserID), wanted) {
				continue
			}
			if id := strings.TrimSpace(acc.ImmichUserID); id != "" {
				return "acct:" + strings.ToLower(id) + "/"
			}
			break
		}
	}
	return "acct:" + strings.ToLower(wanted) + "/"
}

// syncCycle holds what one sync cycle reads from Immich once per account: the
// album list (to find albums by name) and the index of assets this tool
// uploaded (for dedup). Albums of several accounts can run in one cycle, and
// each must see its own account's data, never the primary account's.
type syncCycle struct {
	app *App

	mu       sync.Mutex
	albums   map[string]*albumListing
	assets   map[string]*immich.AssetIndex
	assetsOK map[string]bool
	creating map[string]*sync.Mutex
}

// albumListing is one account's album list, or the error that prevented
// reading it.
type albumListing struct {
	albums []immich.Album
	err    error
}

// newCycle starts a cycle with the primary account's album list and asset
// index, which the sync loop has already fetched. A nil index means the
// global search failed.
func newCycle(a *App, primaryAlbums []immich.Album, albumsErr error, primaryAssets *immich.AssetIndex) *syncCycle {
	return &syncCycle{
		app:      a,
		albums:   map[string]*albumListing{"": {albums: primaryAlbums, err: albumsErr}},
		assets:   map[string]*immich.AssetIndex{"": primaryAssets},
		assetsOK: map[string]bool{"": true},
		creating: map[string]*sync.Mutex{},
	}
}

// albumsFor returns the account's album list, reading it on first use.
func (c *syncCycle) albumsFor(ctx context.Context, scope accountScope) ([]immich.Album, error) {
	c.mu.Lock()
	listing, ok := c.albums[scope.namespace]
	c.mu.Unlock()
	if ok {
		return listing.albums, listing.err
	}
	albums, err := scope.client.GetAlbums(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.albums[scope.namespace]; ok {
		return existing.albums, existing.err
	}
	c.albums[scope.namespace] = &albumListing{albums: albums, err: err}
	return albums, err
}

// rememberAlbum adds an album created during this cycle, so another album
// entry with the same name reuses it instead of creating a second one.
func (c *syncCycle) rememberAlbum(scope accountScope, album immich.Album) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if listing, ok := c.albums[scope.namespace]; ok && listing.err == nil {
		listing.albums = append(listing.albums, album)
	}
}

// lockTitle serializes find-or-create for one album name in one account.
func (c *syncCycle) lockTitle(scope accountScope, title string) func() {
	key := scope.namespace + "\x00" + strings.ToLower(strings.TrimSpace(title))
	c.mu.Lock()
	m, ok := c.creating[key]
	if !ok {
		m = &sync.Mutex{}
		c.creating[key] = m
	}
	c.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// assetsFor returns the account's index of assets uploaded by this tool, or nil
// when the search failed (the dedup state is then trusted without checking).
func (c *syncCycle) assetsFor(ctx context.Context, scope accountScope, logger *slog.Logger) *immich.AssetIndex {
	c.mu.Lock()
	if c.assetsOK[scope.namespace] {
		index := c.assets[scope.namespace]
		c.mu.Unlock()
		return index
	}
	c.mu.Unlock()
	index, err := scope.client.SearchAssets(ctx, "gphotos2immich-go")
	if err != nil {
		logger.Warn("Failed to fetch this account's assets, dedup state will be trusted without verification", "error", err)
		index = nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.assetsOK[scope.namespace] {
		return c.assets[scope.namespace]
	}
	c.assets[scope.namespace] = index
	c.assetsOK[scope.namespace] = true
	return index
}
