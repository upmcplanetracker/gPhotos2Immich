# Configuration Guide

For advanced setups, environments where a Web UI is undesirable, or fully automated deployments, you can configure `gPhotos2Immich` strictly via a `config.json` file.

If you don't use the Web UI, you can disable it entirely by setting the `DISABLE_WEBUI=true` environment variable (`1`/`yes`/`on` work too; an unrecognized value stops startup with an error). Every option below can also be edited from the built-in Web UI, which includes a connection test and live logs.

## Environment Variables

The `IMMICH_API_KEY` and `IMMICH_API_URL` environment variables override the corresponding `config.json` values at runtime. This is useful for key rotation: update the ENV var on your container and the next config read picks it up, even if a `config.json` with an older key exists. With accounts configured, `IMMICH_API_KEY` replaces the key of the **default import account** (in memory only; `config.json` is not changed), so it must belong to that account's Immich user. Other accounts keep their own keys. When neither ENV var is set, `config.json` is used unchanged. Without a `config.json`, the two ENV vars alone are enough and every other option gets its normal default. If neither the file nor the ENV vars provide credentials, the app waits for configuration via the Web UI (or exits if the Web UI is disabled).

### Web UI and container hardening

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | Web UI port, 1 to 65535. Anything else stops startup with an error. |
| `LOG_HEARTBEAT_MINUTES` | `60` | Minutes without log output before a `Heartbeat` line shows the next scheduled jobs. `0` turns it off. |
| `LISTEN_ADDR` | all interfaces | Address the Web UI binds to, e.g. `127.0.0.1` or a LAN IP. Combined with `PORT`. |
| `WEBUI_PASSWORD` | none | Password for HTTP Basic authentication on every route except `GET /healthz`. This or `WEBUI_PASSWORD_FILE` is required; without one the app doesn't start. |
| `WEBUI_PASSWORD_FILE` | none | Reads the password from a file (a Podman or Docker secret). Wins over `WEBUI_PASSWORD`. A trailing newline is ignored. An empty file stops startup, because it would turn the login off. |
| `WEBUI_ALLOW_NO_PASSWORD` | `false` | `true` starts the Web UI without a password. Anyone who can reach the port can then use the stored Immich keys and Google sessions. |
| `WEBUI_USER` | `admin` | Basic authentication user name. |
| `GOOGLE_EXTRA_FORMATS` | | File types to send to Google Photos although it isn't known to take them, e.g. `jxl` or `jxl,psd`. See [file types](#file-types). |
| `DISABLE_WEBUI` | `false` | `true`/`1`/`yes`/`on` runs without the Web UI. An unrecognized value stops startup with an error instead of leaving the UI on. |
| `WEBUI_LOGIN_MAX_FAILURES` | `5` | Wrong logins one client IP may make within `WEBUI_LOGIN_LOCKOUT` before it is locked out. `0` turns the lockout off (failed logins are still logged). |
| `WEBUI_LOGIN_LOCKOUT` | `15m` | Length of the first lockout and the window in which failures are counted. A repeat lockout within a day doubles, up to 24 hours. |
| `WEBUI_TRUSTED_PROXIES` | none | Comma-separated IPs or CIDR ranges of reverse proxies, e.g. `10.89.0.0/16`. Requests from them are attributed to the right-most `X-Forwarded-For` address that is not a trusted proxy. |

The Web UI always sends `nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer` and a Content Security Policy. It caps request bodies at 4 MiB and refuses state-changing requests (`POST`, `DELETE`) that a browser sends from another site. Scripts such as curl or Home Assistant, which send no browser headers, are not affected. Basic authentication covers them: Home Assistant's `rest_command` takes `username`/`password`.

#### Failed logins and lockout

Every wrong login is logged with the username and the client IP, never the password:

```
Web UI login failed user="admin" ip=192.168.1.50 failures=1/5
Web UI login locked out ip=192.168.1.50 for=15m0s lockouts=1
```

A request without credentials is the browser asking for the login prompt and is not counted. After `WEBUI_LOGIN_MAX_FAILURES` wrong logins within `WEBUI_LOGIN_LOCKOUT`, that IP gets `429 Too Many Requests` with `Retry-After`, even with the right password, until the lockout ends. A correct login clears the IP's failures. The state lives in memory, so restarting the container ends every lockout. The log lines have a fixed format for fail2ban or CrowdSec.

The lockout applies to the address the app sees. Behind a reverse proxy, set `WEBUI_TRUSTED_PROXIES` to the proxy's address, otherwise every visitor shares the proxy's IP. Some rootless Podman setups (a user-defined network with the default `rootlessport` port forwarding) also replace the client address with an internal one. If every `ip=` in the log is the same internal address, the lockout is shared by all clients. In that case keep the Web UI on a trusted network, or raise `WEBUI_LOGIN_MAX_FAILURES`.

`GET /healthz` answers `ok` without authentication. The image's `HEALTHCHECK` runs `gphotos2immich healthcheck`, which probes that endpoint on `LISTEN_ADDR`/`PORT` (`127.0.0.1` when listening on all interfaces) and passes when the Web UI is disabled.

The image runs as UID/GID 1000 with no root entrypoint. It works with a read-only root filesystem, all capabilities dropped and `no-new-privileges`. Only `/app/data` and the bind-mounted `/app/config.json` need to be writable by UID 1000. When `config.json` cannot be replaced atomically (a single-file mount, or a read-only config directory), the app rewrites it in place and first stores the complete new file in `data/config.json.pending`. If the container is killed during that write, the next start finishes it; see [Data files and crash safety](#data-files-and-crash-safety).

Give the container time to stop cleanly: a running import or upload saves its progress when it is stopped. The provided [docker-compose.yml](docker-compose.yml) sets `stop_grace_period: 50s` and the [Podman Quadlet unit](podman/gphotos2immich.container) sets `--stop-timeout=50`; the engines' default is 10 seconds.

### Log redaction

Logs are redacted by default. Immich API keys, per-account API keys, Google email addresses, ntfy tokens and access-bearing URL parameters (such as the share key in a Google Photos album URL) are replaced with `[REDACTED]`. This covers both the terminal output and the Web UI's live log view, so logs can be shared without editing them first.

Set `LOG_SECRETS=show` to keep full values in the logs while debugging. Any other value (or leaving the variable unset) keeps redaction enabled. Do not leave `LOG_SECRETS=show` enabled on a shared system.

## Immich versions

The app reads Immich's version at startup and before each sync, and picks the API that fits:

| Immich | Searches | Asset updates |
|--------|----------|---------------|
| before 3.2 | page numbers | `PUT` |
| 3.2 and later | `filter` with cursors | `PATCH` |

Immich 4 still accepts the old API; Immich 5 is to drop it. The log names the version and the API in use when they are new, and suggests an update if Immich is older than version 4. If the version can't be read, or Immich is updated while the app runs, Immich's answers decide.

## API Permissions

Your Immich API key needs these permissions (or use "All" for simplicity):

`asset.read` · `asset.upload` · `asset.update` · `album.create` · `album.read` · `album.update` · `albumAsset.create` · `user.read`

The upload direction (Immich to Google Photos) also needs `asset.download`, and Immich notifications need `notification.create` on the main key. The preflight checks report any key that lacks them.

## Preflight checks

The app checks every credential and endpoint it depends on at startup (right after it connects to Immich), a few seconds after a config change, and when you press **Run checks** on the dashboard. The Web UI button also works when the sync can't start, for example with a broken config, because it then checks `config.json` directly.

| Check | What it does | When it fails |
| --- | --- | --- |
| Immich | `GET users/me` with the main key | Reported. Syncing waits for Immich anyway. |
| Account | `GET users/me` with each account's `immichApiKey`; the user must match `immichUserId` | Albums imported through that account are skipped. A timeout or server error is only a warning. |
| Permissions | `GET api-keys/me` for each distinct key; `all` covers everything | Warning only, listing the missing permissions. Immich versions without the endpoint show "skipped". |
| Google session | The cookies file of each account, and of auto-add, exists and Google accepts it | Private albums that use the session are skipped. A timeout or server error is only a warning. Accounts without a private album only get a warning. |
| Album | `GET` each share link, following redirects | A 404 or 410 skips the album. Other errors are warnings. |
| ntfy | `GET <ntfy url>/v1/health` when ntfy is enabled; no notification is sent | Warning only. |

A failed check never stops the app. Everything that doesn't depend on the failed item keeps syncing. A skipped album is logged (`Skipping album until its preflight check passes`), shown on the Activity page and checked again at its next interval. When a later run passes, for example after you fix a key, the album syncs right away. Results show on the dashboard and in the log (`Preflight check failed kind=... target=... detail=...`). They never contain API keys, email addresses or share URLs.

## Example `config.json`

```json
{
  "apiURL": "http://your-immich-ip:2283/api",
  "defaultImportAccount": "lotte",
  "defaultGoogleAccount": "lotte",
  "debug": false,
  "workers": 4,
  "albumWorkers": 3,
  "strictMetadata": false,
  "skipVideos": false,
  "dedupMode": "safe",
  "updateExistingMetadata": false,
  "repairTimes": false,
  "reuseExistingFiles": false,
  "uiMode": "advanced",
  "accounts": [
    {
      "id": "lotte",
      "name": "Lotte",
      "immichUserId": "immich-user-uuid",
      "immichApiKey": "immich-api-key-for-lotte",
      "googleEmail": "lotte@example.com",
      "webCookiesFile": "./data/lotte-cookies.txt"
    }
  ],
  "googleUpload": {
    "enabled": false,
    "strictAccountMatching": false
  },
  "notifications": {
    "immich": false,
    "immichAccountId": "",
    "onSyncFailed": false,
    "onSessionExpired": false,
    "onImportComplete": false,
    "onUploadComplete": false,
    "ntfy": {
      "enabled": false,
      "url": "https://ntfy.sh",
      "topic": "",
      "token": "",
      "priority": "default",
      "onSyncFailed": false,
      "onSessionExpired": false,
      "onImportComplete": false,
      "onUploadComplete": false
    }
  },
  "googlePhotos": [
    {
      "url": "https://photos.app.goo.gl/YourAlbumLink1",
      "albumName": "Vacation 2023",
      "syncInterval": "12h",
      "uploadToGoogle": false
    },
    {
      "url": "https://photos.app.goo.gl/ExistingAlbumLink",
      "immichAlbumId": "existing-album-uuid",
      "syncInterval": "1h",
      "uploadToGoogle": false
    }
  ]
}
```

`apiKey` is a legacy internal mirror kept for older installations. New configurations should define accounts and the two defaults instead.

## Options

Settings in the Web UI save automatically as you change them. The top bar shows **Saving**, **Saved**, or **Could not save**. Ordinary settings are applied to the running sync immediately. Changing the default import account, the Immich URL, the data directory, the Google uploader paths, or the parallel upload count restarts the application so the connection is rebuilt.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `apiURL` | string | none | Immich API URL, e.g. `http://localhost:2283/api` (required). |
| `defaultImportAccount` | string | first account with a key | Account id that owns new imports and provides the Immich connection. |
| `defaultGoogleAccount` | string | first account with Google | Account id used when a photo's Immich owner has no linked Google account. |
| `apiKey` | string | none | Legacy internal mirror of the default import account's key. Do not set it by hand. |
| `debug` | bool | `false` | Log every photo and dedup decision. When disabled, the log shows a summary per album and progress bars with speed and ETA. Switching it in the Web UI (**Advanced → Diagnostics**) applies immediately; editing `config.json` needs a restart. |
| `workers` | int | `1` | Number of concurrent download/upload workers **per album**. Controls how many photos within a single album are downloaded and uploaded in parallel. Higher values speed up large albums but use more bandwidth and memory. |
| `albumWorkers` | int | `1` | Number of albums processed **concurrently**. Controls how many albums are synced at the same time. Useful when you have many albums configured and want to process several in parallel. |
| `strictMetadata` | bool | `false` | Skip items with missing/invalid dates instead of uploading with current date. Skipped URLs are logged for manual review. |
| `skipVideos` | bool | `false` | Skip all video items entirely. Useful if you only want photos. |
| `dedupMode` | string | `safe` | How the persistent dedup state is reconciled with Immich. See [Dedup modes](#dedup-modes). |
| `updateExistingMetadata` | bool | `false` | Backfill the photographer/source-album description on assets that already exist in Immich. User-edited descriptions are left untouched. |
| `repairTimes` | bool | `false` | Correct the time of items imported earlier that Immich shows some hours off. See [Time zones](#time-zones). |
| `reuseExistingFiles` | bool | `false` | Use the original file if Immich already has it, instead of downloading the item. See [Originals already in Immich](#originals-already-in-immich). |
| `dataDir` | string | `./data` | Folder of the state files and staging folders (see [Data files and crash safety](#data-files-and-crash-safety)). `config.json.pending`, the Google credential and the cookies stay in `./data` unless their own paths are changed. In the container `./data` is `/app/data`; mounting another folder there moves everything and is simpler. |
| `uiMode` | string | `standard` | Interface mode: `simple`, `standard`, or `advanced`. It only changes which Web UI sections are shown. A config with `accounts` opens in `advanced` when `uiMode` is empty. |
| `accounts` | array | `[]` | Immich user to Google account mappings. See [Accounts and routing](#accounts-and-routing). |
| `albumDiscovery.enabled` | bool | `false` | Periodically add new Google Photos albums that have a share link. See [Album picker and auto-add](#album-picker-and-auto-add). |
| `albumDiscovery.accountId` | string | default import account | Account whose Google library is watched. Its browser cookies are used. |
| `albumDiscovery.interval` | string | `6h` | Time between scans. Values under `15m` are raised to `15m`. |
| `albumDiscovery.syncInterval` | string | `12h` | `syncInterval` given to albums the scan adds. |
| `albumDiscovery.addExisting` | bool | `false` | On the first scan, add every album that already has a share link instead of recording a baseline. |
| `googleUpload.enabled` | bool | `false` | Master switch for the optional Immich → Google Photos direction. Each album also needs its own `uploadToGoogle` switch. |
| `googleUpload.gotohpBinary` | string | `gotohp-cli` | Path to the pinned `gotohp-cli` binary. The Docker image ships `/app/gotohp-cli`. |
| `googleUpload.gotohpConfig` | string | `./data/gotohp.config` | Private file where `gotohp-cli` stores the Google credential. Mode 0600. |
| `googleUpload.webCookiesFile` | string | `./data/gphotos-web-cookies.txt` | Optional private cookies.txt for the photos.google.com browser session. Needed only for albums you do not own. Mode 0600. |
| `googleUpload.storageMode` | string | `quota` | `quota` counts uploads against Google storage. `unlimited` uses the unofficial mobile-API behaviour and is off by default. |
| `googleUpload.quality` | string | `original` | `original` or `saver`. |
| `googleUpload.skipLivePhotos` | bool | `false` | Upload only the still of a Live Photo instead of the linked still + video pair. |
| `googleUpload.reuploadDeleted` | bool | `false` | Off by default, so deleting a photo in Google Photos is respected. When on, each run checks the target album and uploads items that are no longer there. Requires a browser session. |
| `googleUpload.threads` | int | `1` | Concurrent uploads. Keep at 1 unless uploads are slow. |
| `googleUpload.strictAccountMatching` | bool | `false` | When on, Immich assets whose owner has no linked Google account are skipped. When off, they fall back to the default Google account. |
| `googleUpload.maxRetries` | int | `3` | Reserved. A failed asset is retried on the next scheduled run. |
| `googleUpload.autoUpdate` | bool | `false` | Reserved. Updating the pinned binary is done through the app image, not at runtime. |
| `notifications.immich` | bool | `false` | Send notifications through Immich's admin notification API. |
| `notifications.immichAccountId` | string | empty | Account mapping id or Immich user id whose API key sends the notification. Empty uses the default import account. |
| `notifications.onSyncFailed` | bool | `false` | Notify when an album cannot be read or an item fails. |
| `notifications.onSessionExpired` | bool | `false` | Notify when Google no longer accepts an account's browser cookies. See [Notifications](#notifications). |
| `notifications.onImportComplete` | bool | `false` | Notify when new photos were imported into Immich. |
| `notifications.onUploadComplete` | bool | `false` | Notify when an Immich album finished uploading to Google Photos. |
| `notifications.ntfy.enabled` | bool | `false` | Send notifications through ntfy as an independent second channel. |
| `notifications.ntfy.url` | string | `https://ntfy.sh` | ntfy server base URL. |
| `notifications.ntfy.topic` | string | none | ntfy topic. Required when ntfy is enabled. |
| `notifications.ntfy.token` | string | none | Optional bearer token for a protected ntfy server. Stored in `config.json`; keep the data directory private. |
| `notifications.ntfy.priority` | string | `default` | `min`, `low`, `default`, `high`, `urgent`, `max`, or `1`–`5`. |
| `notifications.ntfy.onSyncFailed` | bool | `false` | Notify through ntfy when a sync fails. |
| `notifications.ntfy.onSessionExpired` | bool | `false` | Notify through ntfy when Google no longer accepts an account's browser cookies. |
| `notifications.ntfy.onImportComplete` | bool | `false` | Notify through ntfy when an import finishes. |
| `notifications.ntfy.onUploadComplete` | bool | `false` | Notify through ntfy when an Immich album finished uploading to Google Photos. |

### Time zones

Most videos hold their time in UTC only, so Immich shows them hours off, and evening ones on the next day. For new imports, the time zone Google has is added in Immich once it has read the file. That happens only if Immich shows the file at exactly its UTC time. A time zone in the file and dates changed in Immich stay as they are.

Items imported before v1.1.9 can still be off. The log says how many a sync found (`Some items imported earlier are shown some hours off in Immich`). With `repairTimes`, each sync corrects those in the albums it runs, by the same rule. Leave it on or turn it off afterwards; an item is only corrected once. It covers:

- every item of the synced albums that this app uploaded, also those you have since removed from the Immich album
- private albums on a schedule, for items that are still in the Immich album. The log doesn't count these while the setting is off.

Albums no longer in the sync list, and private albums imported only by hand, aren't covered: add them once. The key needs `asset.update`.

## Data files and crash safety

Everything the app remembers lives in the data directory (`/app/data`). Each file is written to a temporary file, flushed and renamed into place, so a crash or power loss leaves either the old or the new version, never a half-written one.

| File | Contents |
| --- | --- |
| `sync-state.json` | Google item → Immich asset map (see [Dedup modes](#dedup-modes)), and the Immich album of each sync-list entry (`album:` keys). Albums imported into another account's library use keys prefixed `acct:<immich user id>/`. |
| `upload-state.json` | What was uploaded to Google Photos, per Immich album. |
| `album-discovery.json` | Albums auto-add has already seen. |
| `pending-descriptions.json` | Description updates not yet written to Immich. Immich ignores descriptions on upload, so they are written afterwards; this file lets them survive a restart. |
| `config.json.pending` | Only during an in-place `config.json` rewrite (see above). |
| `upload-staging/`, `private-staging/`, `import-staging/` | Scratch space for files in transit. Emptied at the start of every run and when the app starts, so files left by a killed run are never uploaded. `import-staging/` holds album videos, so the data volume needs room for the largest video times `workers` × `albumWorkers`. |

What happens after an interruption:

- **Import:** the dedup state is saved at every incremental album update (about every 10%), not only at the end of an album, and on shutdown. A restart repeats at most the last stretch, and Immich's checksum dedup catches anything uploaded twice.
- **Failed albums:** an album that fails as a whole (Google or Immich can't be reached, a page can't be read) runs again after 15 minutes, 1 hour and 4 hours, never later than its interval, and then on its interval until it works again. The same goes for the album discovery scan. Single failed items wait for the next sync.
- **Descriptions:** written once Immich has extracted a file's metadata, because the extraction would overwrite them. After a large import that can take a while; after an hour the description is written anyway. A photo whose upload was cut off before it was recorded gets its description from the next sync, if it has none.
- **Failed downloads and uploads:** only finished items are recorded, so the next sync picks up the rest. A transfer ends after 2 minutes without data, however large the file is.
- **Live and motion photos:** when the video half cannot be fetched because of a network or server error, the photo fails and is retried by the next sync instead of being stored without its video. After 3 syncs in a row the still is imported alone.
- **Startup:** when the app cannot start (for example because Immich or its reverse proxy answers with an error), it tries again every 5 minutes.
- **Private albums:** progress is saved every 25 items and when the run is cancelled.
- **Google Photos upload:** files are uploaded in batches of 100, and each batch is recorded before the next starts. A large album makes progress on every run even when one run hits the one-hour limit. Assets that gotohp skips are tried again after a day, and so is a photo that Google refuses to add to the album (for example because it was deleted there); it doesn't hold up the others.
- **`config.json`:** when an in-place write fails (disk full), the previous content is put back. On start, an interrupted in-place write is finished only when `config.json` is a truncated copy of `config.json.pending`. Any other content (for example a hand edit) is left alone, and the pending file is kept as `config.json.pending.unapplied` for you to inspect.
- **Damaged state files:** a state file that cannot be parsed is renamed to `<name>.corrupt-<UTC time>` and the app starts with a fresh state; the log names the file. Without the rename the first save would overwrite it. A file that cannot be read at all (permissions) is left untouched and the app does not save that state until it can read it.
- **Damaged `config.json`:** the Web UI refuses to save over a `config.json` it cannot read or parse (HTTP 409), because the save would drop every field the form does not send. Fix the file by hand first.

## Dedup modes

The app keeps a persistent map of Google Photos item IDs to Immich asset IDs in `data/sync-state.json`. `dedupMode` controls what happens when that map points at an asset that no longer exists in Immich.

| Mode | Deleted by you | Replaced by immich-compressor | Best for |
| --- | --- | --- | --- |
| `safe` (default) | Stays deleted; the app does not re-upload it. | The compressed replacement is found by its `gp_<id>` filename and adopted automatically, so the original is not downloaded again. | Most users. Respects intentional deletions and compression. |
| `repair` | Re-downloaded and uploaded again. | The compressed replacement is adopted first, so no duplicate is created. | Restoring photos you deleted by accident. |
| `fast` | The app trusts the local state without checking Immich. | Not detected; the old asset ID stays in the state. | Very large libraries where the verification search is too expensive. |

What about duplicates? Immich deduplicates uploaded bytes by SHA-1 checksum. When you delete a duplicate in Immich, `safe` mode does **not** bring it back. If the deleted asset was the app's copy and the original remains, the app treats the item as intentionally deleted and skips it. If you want the app to restore anything missing, use `repair`.

If you compress originals with a tool such as [immich-compressor](https://github.com/Navilois/immich-compressor), the compressed asset gets a new Immich ID and a filename like `gp_<id>.cmp.jpg`. `safe` and `repair` both recognise that filename and adopt the new ID, so the original is not re-downloaded.

### Originals already in Immich

Google leaves the location out of photos it shares, so a photo from a shared album isn't the same file as the one your phone sent to Immich, and Immich keeps both. With `reuseExistingFiles`, the app first asks Immich for the original, using the checksum Google keeps of it. If your library has that file, it is added to the album and nothing is downloaded.

- Only originals in the library that the album imports into are found, and not those in the trash.
- The photo in Immich isn't changed. Only `updateExistingMetadata` adds a description, if it has none.
- An edit made in Google Photos, such as a crop, may be missing, because Immich has the original. That is why it is off by default.
- Items imported before you turn it on stay as they are.

## Album Options

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `googlePhotos[].url` | string | none | Google Photos shared album link. Required unless `googleAlbumKey` is set. |
| `googlePhotos[].googleAlbumKey` | string | none | Google album key, set by the album picker and auto-add. An entry with a key and no `url` is a **private album**, synced through the import account's browser session. |
| `googlePhotos[].source` | string | empty | `picker`, `auto`, or empty for a pasted link. Informational. |
| `googlePhotos[].albumName` | string | auto-detected | Optional override for the Immich album name. If omitted, the Google album title is used. After the first sync the Immich album is remembered by its ID, so renaming it in Google or Immich doesn't create a second one; changing `albumName` here selects (or creates) the album with that name. |
| `googlePhotos[].syncInterval` | string | `24h` | How often to re-check this album (e.g. `12h`, `60m`, `1h30m`). |
| `googlePhotos[].immichAlbumId` | string | auto-matched | Existing Immich album id. The Web UI selects an exact title match among your own albums automatically. Albums that other users share with you are only used if you choose them. Leave empty to create the album on the first import when the Google album has photos. The album is looked up and created in the import owner's own library. If Immich's album list cannot be read, the album is skipped for that cycle instead of risking a duplicate album, and retried on the next. |
| `googlePhotos[].immichAccountId` | string | default import account | Advanced import owner. Use the account `id` or its Immich user UUID. Empty uses the default import account. An id that matches no account (for example a deleted one) fails the album instead of importing it into the default library. |
| `googlePhotos[].uploadToGoogle` | bool | `false` | Upload new assets from the linked Immich album back to this shared Google Photos album. Not available for private albums (no `url`). |
| `googlePhotos[].upload.storageMode` | string | inherited | Per-album override for `quota` or `unlimited`. |
| `googlePhotos[].upload.quality` | string | inherited | Per-album override for `original` or `saver`. |
| `googlePhotos[].upload.skipLivePhotos` | bool | inherited | Per-album override for Live Photo handling. |

## Google Photos upload

The upload feature is optional and per album. It uses the pinned [`gotohp`](https://github.com/xob0t/gotohp) CLI and the reverse-engineered Google Photos mobile API.

Google credentials and browser cookies are managed per account under **Accounts & Users**. Open the account, choose **Edit account**, and replace the Google credential or browser cookies. The default Google account uploads when the Immich owner has no linked Google account.

- A Google credential is optional. Without it, the account can still import and receive notifications, but cannot upload to Google Photos.
- Browser cookies are optional. They are only needed for shared albums someone else owns and for private album imports. Albums you own upload without cookies.
- Immich v3 removed album assets from its album response. The app reads album contents through `POST /search/metadata`, so uploads work on v3 and later.

The fastest route to a Google credential is Google Embedded Setup:

1. Open `https://accounts.google.com/EmbeddedSetup`.
2. Sign in and click **I agree**. The page may keep loading, that is expected.
3. In DevTools, open Application or Storage, Cookies, `accounts.google.com`, and copy the `oauth_token` value.
4. Paste it into the account editor and save.

The credential is stored by `gotohp-cli` in `googleUpload.gotohpConfig` with mode 0600 and grants full access to that Google account. Prefer a dedicated account, and do not expose the Web UI without authentication.

There are two access routes, because Google's mobile API and its web app do not allow the same things:

- **Albums you own** use the account's Google credential. The album key is resolved from the public share URL and the upload is added with the mobile API.
- **Albums someone else owns and shared with you** use the browser cookies of the account that uploads the files. Add a Netscape `cookies.txt` for `photos.google.com` under that account, in **Browser cookies**; the default Google account is the usual one. The app uploads the files to your library, then adds them to the shared album through the web session. Without this session, a shared album cannot receive uploads.

Uploads read the original files from Immich, so the Immich API key used for the connection also needs the **Download assets** permission (`asset.download`). Without it Immich answers `403 Missing required permission: asset.download` and nothing can be uploaded. Imports and notifications keep working with a key that lacks it; add the permission only when you use the upload direction.

Browser cookies expire eventually. If **Verify mapping** or an upload reports that the session is expired, export the cookies again for that account. The session grants full access to the Google account, so keep the data directory private.

The upload direction also requires the Google album to be shared with you and **Collaborate** to be enabled. The album key is resolved from the public share URL and shown by **Verify mapping**. When a browser session is connected, verification also labels the album as owned or shared.

Live Photos are uploaded as a linked still + video pair by default. Set `skipLivePhotos` to upload only the still. Motion photos from Android phones are sent as one file, which contains the clip.

#### File types

Files Google Photos isn't known to take (JPEG XL, PSD, SVG, some raw formats) stay in Immich, and the log says how many of which type. As soon as Google adds one, you don't have to wait for an update of this app: set for example `GOOGLE_EXTRA_FORMATS=jxl` and restart. Files left out before follow within a day.

It is off by default because nobody can say what Google does with such a file today: refuse it, or store something it can't show. Try it with an album that holds one of them. A refused file is tried again on every run, so take the type out again if that happens.

Assets that came from Google Photos are never uploaded back. The dedup state is the main record; assets named the way this app names its imports (`gp_<item id>.<ext>`) are also skipped, so a lost state file cannot send imports back to Google.

The optional re-upload check (`reuploadDeleted`) only runs on a complete album listing from Google. If the listing is missing, malformed or cut short, the check is skipped for that run instead of re-uploading photos that are still there.

Deletions are never propagated. Removing a photo from Immich or Google Photos does not delete it on the other side.

### Unlimited storage

The optional `unlimited` storage mode makes the uploader identify as a Pixel phone. Google then stores the upload without charging your storage quota. This is an unofficial mobile-API behavior, not a Google feature. There are no known reports of accounts being banned for using it, but Google can change or enforce this at any time. The default is `quota`; enable `unlimited` only if you accept that risk.

## Accounts and routing

The Web UI shows three experience modes, stored in `uiMode`:

- `simple`: Overview, Connection, Albums, Accounts, and Logs. The Accounts page is read-only and shows only the default import account.
- `standard`: Adds sync behavior, deduplication, Google upload, private albums, notifications, and account management.
- `advanced`: Adds the per-album import owner and every setting.

The mode only controls which sections the interface shows. Accounts and settings created in another mode keep working in the background.

An account combines one Immich user with that user's Immich API key and, optionally, a Google Photos credential and browser cookies. The first account becomes the default import account and provides the Immich connection.

The Web UI stores two independent defaults:

- `defaultImportAccount`: owns new photos imported from shared albums and supplies the Immich connection.
- `defaultGoogleAccount`: uploads photos whose Immich owner has no linked Google account.

Changing the default import account restarts the app because the connection key changes. Changing the default Google account applies live.

### Account fields

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `accounts[].id` | string | Immich user id | Stable mapping id. Used by `googlePhotos[].immichAccountId`. |
| `accounts[].name` | string | Immich user name | Display name, for example `Lotte`. |
| `accounts[].immichUserId` | string | none | Immich user UUID. It is matched against each asset's `ownerId` (required). |
| `accounts[].immichApiKey` | string | none | Immich API key for this person. Required for imports and notifications as this person. |
| `accounts[].googleEmail` | string | none | Google account in `gotohp-cli` that uploads this person's photos. |
| `accounts[].webCookiesFile` | string | generated | Optional `cookies.txt` for shared albums and private imports. |
| `accounts[].isDefault` | bool | `false` | Legacy fallback flag. The Web UI now uses `defaultGoogleAccount`; the backend keeps this field in sync. |

A pasted `oauth_token` is stored by `gotohp-cli` in `googleUpload.gotohpConfig`, and a pasted `cookies.txt` is stored with mode 0600. The Web UI never shows those values again. Account Immich API keys and the ntfy token live in `config.json`, so keep that file private (`chmod 600`). The server never sends them to the browser either: `/api/config` and `/api/accounts` answer `__stored__` in their place, and sending `__stored__` back keeps the stored value.

### Reset accounts

**Reset accounts** clears every account, Immich API key, Google credential, cookie file, notification target, ntfy token, and Immich album ID. Album URLs, names, and sync intervals stay. The app returns to the first-run setup. Photos already imported into Immich are not deleted.

Use it when you want a clean configuration without deleting your album links one by one. The reset also turns off Google upload for every album, because no Google account remains.

### Why ownership matters

Immich assigns every imported asset to the owner of the API key that calls `POST /assets`. To import a shared album as your sister, use her Immich API key as the account for that album, or choose her under the album's Advanced **Import owner** control. The importer then uploads with her key and Immich records her as the owner.

In the other direction, the uploader reads each asset's `ownerId` and looks up the linked mapping. Photos owned by your sister upload with her Google account, and photos you own upload with yours. Set `googleUpload.strictAccountMatching` to skip owners without a mapping. When it is off, unmapped owners fall back to the default Google account.

## Importing for several people

One gPhotos2Immich instance can import for several people on the same Immich server.

**One Web UI login for everyone.** The Web UI has a single login (`WEBUI_USER` / the password secret). It is the admin console for the whole instance: whoever logs in sees and manages every account, Immich API key and Google session. It has no per-person logins, so give the login only to whoever runs the instance. The other people never need it; they just see the photos in their own Immich.

**Accounts.** Each person gets an account under **Accounts & Users** with their Immich user and **their own Immich API key**, created in Immich under *Account Settings → API Keys* while logged in as that person. Immich makes whoever owns the API key the owner of each upload, so the key decides whose library a photo lands in. One account is the *default import account*. Its key is the main connection, and it owns every album that doesn't say otherwise.

**Which album goes to whom.** Every album in the sync list has one **Import owner** (`immichAccountId`). The control shows on each album when the Web UI is in Advanced mode. The album is imported with that account's key into that person's library: finding or creating the Immich album, uploads, Live Photo links, adding to the album and description updates all use that key, and that account's dedup entries are kept separate, so the same Google album can be imported for one person without being skipped for another. If it's left empty, the album goes to the default import account. Private albums also use that account's Google browser session.

**One album, two people.** An album has exactly one import owner, so don't list the same share link twice to import it for two people. Import it once, then share it inside Immich: open the album in Immich and add the other user under **Share** (or use Immich partner sharing). Both people see the same photos, which are stored once.

The preflight checks confirm that each account's key works and belongs to the right Immich user. If one person's key breaks, only that person's albums are skipped.

## Notifications

Notifications are optional. Two independent channels are available:

- **Immich** sends a notification through the admin notification API. Choose the default import account or another linked account with an Immich API key. That account's key is used, and the notification appears in that person's Immich account. The key needs `notification.create`, which Immich currently grants to admin keys with all permissions.
- **ntfy** posts to `notifications.ntfy.url` and `notifications.ntfy.topic`. Use `https://ntfy.sh` or your own server, and add a bearer token if the topic is protected.

Each channel has its own event switches. If one channel fails, the other still sends, and a failed notification never interrupts a sync. An album that Google returns only partly (a later page fails to load) is imported as far as it was read and counted as a failed album, so it shows up in the sync-failed notification instead of passing silently. The **Send test notification** button reports the exact error for the chosen channel.

**When a Google session expires** (`onSessionExpired`): browser cookies stop working after a while, or when you sign out or change the password. Private albums, auto-add and uploads to albums you don't own then fail; albums with a share link keep syncing. With this switch on, the saved cookies are tried a minute after the start and then every 6 hours. If Google refuses them twice in a row, a minute apart, you get one message with the name of the account, and a reminder every week until you replace them. A timeout or an error at Google sends nothing.

Everything is configured under **Notifications** in the Web UI. The Immich target list only offers accounts with a working Immich API key. ntfy settings and the access token are stored in `config.json`, so keep the data directory private.

## Album picker and auto-add

Both features read the album list of a Google account through its browser session, so the account needs a `cookies.txt` for `photos.google.com` under **Accounts & Users**.

**Choose from Google Photos** on the Albums page lists every album in the chosen account, owned and shared, and marks the ones already in the sync list. Tick albums, pick a sync interval and press **Add**:

- An album **with a share link** is added as a normal entry with that link. It syncs through the public scraper, exactly like a pasted link.
- An album **without a share link** is added as a **private album** (`googleAlbumKey` and no `url`). It syncs on its interval through the browser session, the same importer as the Private albums tab, so originals are downloaded and items imported by either path are not imported twice. Private albums are import-only.
- Imported photos belong to the chosen account's Immich user (`immichAccountId`).

**Auto-add new albums** (Sync behavior, `albumDiscovery`) scans the watched account on an interval and adds albums that have a share link and are not in the sync list yet:

- The first scan for an account records the albums that already exist and adds nothing, unless `addExisting` is on. Changing the watched account records a new baseline.
- An album without a share link is not added. It is picked up once someone creates a link for it.
- An album is remembered once it is added. Removing it from the sync list does not bring it back. The remembered albums live in `data/album-discovery.json`; delete that file to start over.
- Additions are logged and shown on the Activity page. A failed scan (for example an expired browser session) is logged as a warning and retried after 15 minutes, 1 hour and 4 hours, then on the interval.
- A restart continues the scan schedule instead of scanning again.
- A scan only uses a complete album list. If Google's list cannot be read to the end, the scan fails and is retried, so a baseline never misses albums that exist.

### Preview a sync

An album you paste or pick syncs at once. To see first what it would bring, use **Preview a link first** on the Albums page: it counts what would be downloaded, with the first and last date, what Immich already has, and what your settings leave out. **Add this album** then puts it in the sync list. Each album in the list has a **Preview sync** button that does the same with the saved settings.

- A preview writes nothing, neither to Immich nor to the dedup state. It reads the whole album list from Google, so a large album takes a while.
- The sync uses the same rules, so the numbers match unless something changes in between. One case can't be known before the download: Immich may already have a file under another name, for example from your phone. It is then downloaded, but not stored twice.
- Private albums are covered too. The upload to Google Photos isn't.

The settings page autosaves the whole album list. Albums added by the picker or the scan while the page is open are kept on the next save. A row with a Google album key is only removed when you delete it in the UI.

## Private album import (experimental)

Private albums are the albums in your own Google Photos account. They use the browser cookies of the default import account: open **Accounts & Users**, edit that account, and add a `cookies.txt` for `photos.google.com` under **Browser cookies**. The file is stored at the account's `webCookiesFile` with mode 0600.

Open **Private albums**, choose an album, pick an existing Immich album or create a new one, and press **Import**. The importer downloads the original files, skips items it already imported, and shows progress on the same page. It is manual and does not propagate deletions. For a schedule, add the album through **Albums → Choose from Google Photos** instead.

One album is imported by one run at a time: if the schedule is already importing it, a second start reports that it is already being imported. A run stops when the app restarts or its config changes, after saving what it imported so far.

Limitations: Live Photo motion is imported as the still only. If Google asks for a fresh browser session, export the cookies again and reconnect. The feature is experimental.

## Web API Endpoints

When the Web UI is enabled, the embedded server provides the following endpoints:

| Endpoint | Method | Description |
| --- | --- | --- |
| `/api/sync` | `POST` / `GET` | Trigger an immediate sync run of all configured albums outside their normal sync interval. Calls that a browser marks as coming from another website are refused. Returns `{"status":"ok","message":"Sync triggered"}`. |
| `/sync_now` | `POST` / `GET` | Alias for `/api/sync`, convenient for Home Assistant buttons or curl commands. |
| `/api/preview` | `POST` | What a sync of an album would do now, without changing anything. The body has the fields of an entry of `googlePhotos`, for example `{"url":"https://photos.app.goo.gl/...","immichAccountId":""}`; the album need not be in the list. Returns `items` and what they consist of: `newPhotos`, `newVideos`, `inAlbum`, `toAlbum`, `deleted`, `noDate`, `videosOff`. One at a time; a second one gets `409`. |
| `/api/status` | `GET` | Return current album synchronization progress, Immich connection status, and `lastRun`/`nextRun` timestamps. |
| `/sync/status` | `GET` | Alias for `/api/status`. |
| `/api/logs` | `GET` | Return the latest raw application logs. |
| `/api/activity` | `GET` | Return the structured activity snapshot used by the dashboard. |
| `/api/live` | `GET` | Server-Sent Events stream with activity snapshots and structured events. |
| `/api/config` | `GET` / `POST` | Retrieve or update the application configuration. Stored keys and tokens read as `__stored__`; posting that back keeps them. |
| `/api/immich/users` | `GET` | List Immich users for the account wizard dropdown. |
| `/api/accounts` | `GET` / `POST` / `DELETE` | Read accounts plus the two defaults; save one account; or delete one by `?id=<id>` or `{"id":"..."}`. |
| `/api/accounts/reset` | `POST` | Remove all accounts, credentials, notification target, ntfy token, and Immich album IDs while keeping album URLs and intervals. |
| `/api/test-connection` | `POST` | Check an Immich URL and key without saving them. Body `{"apiURL","apiKey"}`; `__stored__` as key tests the stored one, of the account in `accountId` or of the default import account. |
| `/api/setup/account` | `POST` | Create the first account when the app is not running yet, for example after a reset. Body `{"apiURL","name","immichApiKey"}`. |
| `/api/primary-profile` | `POST` | Legacy compatibility endpoint. Prefer `/api/accounts`. |
| `/api/notifications/test` | `POST` | Send one test notification through `immich` (default) or `ntfy`, using `{"channel":"ntfy"}`. |
| `/api/google/account` | `GET` / `POST` / `DELETE` | Legacy gotohp credential endpoint. The Web UI now manages Google credentials through accounts. |
| `/api/google/web-session` | `GET` / `POST` / `DELETE` | Legacy browser-session endpoint. The Web UI now manages cookies through accounts. |
| `/api/google/albums` | `GET` | List Immich albums for automatic target matching and upload mapping. |
| `/api/google/verify` | `POST` | Resolve a share URL, return its title and item count, and classify the album as owned or shared. |
| `/api/google/upload` | `POST` | Run the Immich to Google Photos upload for one configured album. |
| `/api/google/private/albums` | `GET` | List private albums in the connected Google account. |
| `/api/google/private/import` | `POST` | Start importing one private album into Immich. |
| `/api/google/private/status` | `GET` | Return the private import job status. |
| `/api/google/private/cancel` | `POST` | Cancel the running private import. |
| `/api/google/library/albums` | `GET` | List every album of an account for the album picker. Query `account=<id>` (empty: default import account) and `refresh=1` to bypass the 60-second cache. |
| `/api/google/library/add` | `POST` | Add picked albums to the sync list. Body `{"account":"","keys":["<albumKey>"],"syncInterval":"12h"}`. |
| `/api/preflight` | `GET` / `POST` | `GET` returns the latest preflight report (`{"status":"not_run"}` before the first run). `POST` runs the checks now and returns the report; a second `POST` while one is running gets `409`. |
| `/healthz` | `GET` | Liveness check. Always unauthenticated; returns `ok`. |
