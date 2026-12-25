package web

import (
	"strings"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/syncback"
)

// storedSecret stands in for a stored API key or token in everything the Web
// UI is sent. The page only needs to know that one is set; sent back
// unchanged, it means "keep the stored value".
const storedSecret = "__stored__"

// maskSecret replaces a secret that is set with storedSecret.
func maskSecret(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return storedSecret
}

// submittedSecret returns the value a client submitted, or stored when it sent
// the placeholder back.
func submittedSecret(value, stored string) string {
	if strings.TrimSpace(value) == storedSecret {
		return stored
	}
	return value
}

// maskConfigSecrets replaces every secret in a decoded config.json: apiKey,
// accounts[].immichApiKey and notifications.ntfy.token. Names are compared
// without case, as encoding/json does when it reads the file.
func maskConfigSecrets(doc map[string]any) {
	for key, value := range doc {
		switch {
		case strings.EqualFold(key, "apiKey"):
			maskField(doc, key)
		case strings.EqualFold(key, "accounts"):
			accounts, _ := value.([]any)
			for _, account := range accounts {
				maskNamed(account, "immichApiKey")
			}
		case strings.EqualFold(key, "notifications"):
			settings, _ := value.(map[string]any)
			for name, channel := range settings {
				if strings.EqualFold(name, "ntfy") {
					maskNamed(channel, "token")
				}
			}
		}
	}
}

func maskNamed(value any, name string) {
	object, _ := value.(map[string]any)
	for key := range object {
		if strings.EqualFold(key, name) {
			maskField(object, key)
		}
	}
}

// maskField masks doc[key]. A value that is not a string is a mistake in the
// file, and may still be a key.
func maskField(doc map[string]any, key string) {
	if text, ok := doc[key].(string); ok {
		doc[key] = maskSecret(text)
	} else if doc[key] != nil {
		doc[key] = storedSecret
	}
}

// maskAccount returns the account without its Immich API key.
func maskAccount(account syncback.AccountMappingStatus) syncback.AccountMappingStatus {
	account.ImmichAPIKey = maskSecret(account.ImmichAPIKey)
	return account
}

func maskAccounts(accounts []syncback.AccountMappingStatus) []syncback.AccountMappingStatus {
	out := make([]syncback.AccountMappingStatus, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, maskAccount(account))
	}
	return out
}

// storedAccountKey returns the stored Immich key of the account with this ID,
// or "" when there is none.
func storedAccountKey(accounts []config.AccountMapping, id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	for _, account := range accounts {
		if strings.EqualFold(config.NormalizeAccount(account).ID, id) {
			return strings.TrimSpace(account.ImmichAPIKey)
		}
	}
	return ""
}

// restoreStoredSecrets puts the stored values back where a submitted config
// holds the placeholder.
func restoreStoredSecrets(submitted *config.Config, stored config.Config) {
	submitted.ApiKey = submittedSecret(submitted.ApiKey, stored.ApiKey)
	submitted.Notifications.Ntfy.Token = submittedSecret(submitted.Notifications.Ntfy.Token, stored.Notifications.Ntfy.Token)
	for i, account := range submitted.Accounts {
		submitted.Accounts[i].ImmichAPIKey = submittedSecret(account.ImmichAPIKey,
			storedAccountKey(stored.Accounts, config.NormalizeAccount(account).ID))
	}
}
