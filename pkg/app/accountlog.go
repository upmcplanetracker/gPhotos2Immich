package app

import (
	"sort"
	"strings"

	"warreth.dev/gphotos2immich/pkg/config"
)

// mainAccountLabel names the main connection when there are no accounts and
// the Immich user name is not known yet.
const mainAccountLabel = "main"

// accountLabel returns the name of the Immich account whose API key imports
// the album, for log lines. It follows immichClientFor: an album without an
// import owner, or whose owner has no API key, imports with the main key,
// which belongs to the default import account.
func (a *App) accountLabel(ac config.GooglePhotosConfig) string {
	cfg := a.Config()
	if cfg != nil {
		if wanted := strings.TrimSpace(ac.ImmichAccountID); wanted != "" {
			if acc, ok := cfg.FindAccount(wanted); ok && strings.TrimSpace(acc.ImmichAPIKey) != "" {
				return accountName(acc)
			}
		}
		if id := strings.TrimSpace(cfg.DefaultImportAccount); id != "" {
			if acc, ok := cfg.FindAccount(id); ok {
				return accountName(acc)
			}
		}
	}
	a.cfgMu.RLock()
	name := strings.TrimSpace(a.immichUserName)
	a.cfgMu.RUnlock()
	if name != "" {
		return name
	}
	return mainAccountLabel
}

func accountName(acc config.AccountMapping) string {
	if name := strings.TrimSpace(acc.Name); name != "" {
		return name
	}
	if id := strings.TrimSpace(acc.ID); id != "" {
		return id
	}
	return strings.TrimSpace(acc.ImmichUserID)
}

// accountTotals sums one account's album results in a sync cycle.
type accountTotals struct {
	albums       int
	albumsFailed int
	added        int
	skipped      int
	failed       int
}

// logCycleTotals logs one "Sync totals" line per account, sorted by name,
// and a "Sync cycle finished" line with the totals of the whole cycle.
func (a *App) logCycleTotals(results []albumRunResult) {
	if len(results) == 0 {
		return
	}
	byAccount := make(map[string]*accountTotals)
	var all accountTotals
	for _, result := range results {
		name := result.Account
		if name == "" {
			name = mainAccountLabel
		}
		t, ok := byAccount[name]
		if !ok {
			t = &accountTotals{}
			byAccount[name] = t
		}
		for _, sum := range []*accountTotals{t, &all} {
			sum.albums++
			sum.added += result.Added
			sum.skipped += result.Skipped
			sum.failed += result.Failed
			if result.Err != nil {
				sum.albumsFailed++
			}
		}
	}

	names := make([]string, 0, len(byAccount))
	for name := range byAccount {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t := byAccount[name]
		a.Logger.Info("Sync totals", "account", name, "albums", t.albums, "albums_failed", t.albumsFailed,
			"added", t.added, "skipped", t.skipped, "failed", t.failed)
	}
	a.Logger.Info("Sync cycle finished", "accounts", len(names), "albums", all.albums, "albums_failed", all.albumsFailed,
		"added", all.added, "skipped", all.skipped, "failed", all.failed)
}
