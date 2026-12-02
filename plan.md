# Plan: album picker, auto-add, fork cleanup, hardening

## Decisions (answered)

- **Q1 Albums with no share link:** picker adds them as **scheduled private albums**. They sync on their interval
  through the existing `privateimport.Service`, using that account's browser cookies, and get originals.
- **Q2 Auto-add scope:** only albums that **have a share link** (owned or shared).
- **Q3 Delivery:** feature branch plus PR on `upmcplanetracker/gPhotos2Immich`.
- **Extra:** strip the README down to a fork notice ("coded with Claude"), keep only the amd64 Docker workflow plus
  Dependabot, and harden: Web UI auth, listen address, HTTP hardening, container hardening.

Left alone: upload direction (`gotohp`), the private-albums tab, the scraper, and the notification events.

## 1. Album picker

### Config (`pkg/config`, all optional and backward-compatible)
```jsonc
"googlePhotos": [{
  "url": "",                    // empty => private album (needs googleAlbumKey)
  "googleAlbumKey": "AF1Qip…",  // Google album key from the picker/discovery
  "source": "picker|auto",      // "" = manual (pasted link)
  ...existing fields
}]
```
- `GooglePhotosConfig.ScheduleKey()` returns `url`, or `private:<key>` when there's no URL.
  `GooglePhotosConfig.IsPrivate()` reports a URL-less entry.
- Validation: requires `url` **or** `googleAlbumKey`, and rejects `uploadToGoogle` on a private entry
  (the upload direction needs a share link, and that part is out of scope).
- `Config.WebCookiesFileFor(accountID)` gives the cookies of the default import account for `""`
  and that account's own file otherwise. This is the same rule the private tab and accounts page use.

### Sync loop (`pkg/app`)
- The schedule maps are keyed by `ScheduleKey()` instead of `URL`.
- `processAlbum` sends private entries to a new `processPrivateAlbum`. That function builds a
  `privateimport.Service` with the album's Immich client and the account's web client, resolves or creates the
  Immich album with the existing `resolveAlbumID`, runs `Import`, and maps progress onto the Activity page.

### Web (`pkg/web/library.go`)
- `GET /api/google/library/albums?account=<id>` lists every album (owned and shared) for that account's
  session. It's cached for 60 s (`?refresh=1` bypasses the cache) and annotated with `inSyncList` and `private`
  (no share link).
- `POST /api/google/library/add {account, keys[], syncInterval}` looks up each key in the fresh list and appends
  link entries (or private entries) with `source: "picker"`. It skips duplicates and saves through the shared
  config writer.
- **Shared config writer** `web.AddAlbumsToConfig(path, albums)`: takes the same package-level lock as
  `saveConfig`, edits the raw JSON map (so extra fields survive), validates, then writes.

### Stale-UI protection
The UI autosaves the whole `googlePhotos` list. Discovery can add an album while the page is open, so
`saveConfig` **keeps on-disk entries that have a `googleAlbumKey` but are missing from the incoming list**,
unless the request lists that key in a transient `removedAlbumKeys` field, which the UI sends when the user
deletes a row. Manually pasted rows (no key) behave exactly as before.

## 2. Auto-add new albums (`pkg/discovery`, off by default)
```jsonc
"albumDiscovery": {
  "enabled": false,
  "accountId": "",       // whose Google library to watch; "" = default import account
  "interval": "6h",      // scan interval
  "syncInterval": "12h", // interval given to auto-added albums
  "addExisting": false   // first scan: false = baseline only, true = add everything with a link
}
```
- Seen-set state lives in `data/album-discovery.json` (`{accountId, seen[]}`).
  - The **first scan**, or a scan after the account changes, records every current album as seen. If
    `addExisting` is set, it adds them instead.
  - **Later scans** add new albums that have a share link and are not already synced (matched by key or URL).
    An album is only marked seen once it's added or already in the list. That way an album that gets a link later is
    still picked up, and an album the user removes is never re-added.
- Albums are added with `source: "auto"` through the shared writer, then the live config is reloaded.
- Each addition is logged and recorded in Activity. An expired session logs a warning and leaves the
  sync running.

## 3. Fork cleanup
- Shorter `README.md`: fork notice (fork of warreth/gPhotos2Immich, coded with Claude), what's different,
  quick start (Podman Quadlet + compose) with `ghcr.io/upmcplanetracker/gphotos2immich`, the env table, and
  a link to `CONFIGURATION.md`, which stays the full reference.
- Remove `pullfrog.yml`. Keep the Docker workflow pinned to `linux/amd64` (push to master → `latest` + `sha`;
  tags `v*`; manual dispatch). Add `.github/dependabot.yml` for gomod, docker and github-actions.

## 4. Hardening
- **Web UI auth:** `WEBUI_PASSWORD` or `WEBUI_PASSWORD_FILE`, with an optional `WEBUI_USER` (default `admin`). Uses HTTP Basic
  auth with a constant-time compare and covers every route except `GET /healthz`. Off when unset, with a startup
  warning.
- **Listen address:** `LISTEN_ADDR` (default all interfaces, as before) combined with `PORT`.
- **HTTP:** `ReadHeaderTimeout`/`ReadTimeout`/`IdleTimeout` (no write timeout because `/api/live` is SSE),
  `MaxBytesReader` on request bodies, and a same-origin check on state-changing methods (`Sec-Fetch-Site`/`Origin`).
  Adds `nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and a CSP compatible with the
  inline UI.
- **Container:** pinned `golang:1.25-alpine3.22` / `alpine:3.22` bases, `-trimpath -ldflags "-s -w"`, a
  root-owned read-only binary, `USER 1000:1000` with no root/su-exec path, and a `HEALTHCHECK` through a
  `gphotos2immich healthcheck` subcommand (no wget needed). Config writes fall back to an in-place write when the
  temp file can't be created, so it works with `ReadOnly=true` + `--cap-drop=ALL` + a writable `data/` and bind-mounted config.

## Verification
- Unit tests for config, the discovery service, library endpoints, stale-UI merge, the auth/origin middleware, the healthcheck,
  and the private schedule key.
- `go vet ./...` and `go test ./...` (run with local Go 1.24 in a scratch copy because the 1.25 toolchain download is
  blocked here). The CI Docker build runs on 1.25.
- **Manual (Eric):** picker lists albums; an add shows up in `config.json`; the next cycle imports, including a
  private album; discovery baseline, then a new album appears after creating a shared link; auth prompt; Quadlet with
  `ReadOnly=true`.
