# Plan: boundary audit — silent loss, crashes, duplicate work on retry

Scope: every external boundary (file I/O, Immich/Google HTTP, timestamps, env vars, container restarts).
Code style is out of scope. Each finding lists the failure, then the fix.

## Findings

### File I/O and partial writes
| ID | Where | Failure | Fix |
|----|-------|---------|-----|
| F1 | `state.SyncState.Save` | `dirty` cleared before the write, so a failed write drops entries for good; fixed `.tmp` name lets two concurrent saves interleave and an older snapshot overwrite a newer one; no fsync. A `null` state file leaves a nil map and `Set` panics. | `fsutil.WriteFileAtomic` (unique temp, fsync file + dir); save lock; re-mark dirty on failure; never nil map. |
| F2 | `upload.State` | No fsync; `null` album/asset entries panic in `Album`, `AlbumSummary`, `PendingAlbumAdds`. | Atomic write; drop nil entries on load. |
| F3 | `sync-state.json` / `upload-state.json` load | Corrupt file → "starting fresh" → first save overwrites it. Whole history lost, every album re-downloaded. | Corrupt file is moved to `*.corrupt-<UTC time>` before starting fresh, and the log names it. |
| F4 | discovery state, browser cookies | Non-atomic `.tmp` + rename without fsync. | `fsutil.WriteFileAtomic`. |
| F5 | `config.json` in-place fallback (bind mount) | `O_TRUNC` then write: a kill mid-write leaves a truncated config and the app refuses to start. | Write a journal (`data/config.json.pending`) first; startup finishes an interrupted write when the config is a prefix of the journal. Rename path fsyncs the directory. |
| F6 | Web config writers (`saveConfig`, `persistAccounts`) | Read/parse errors ignored, so a corrupt or unreadable config is silently replaced by whatever the form sent (accounts, ntfy, upload extras lost). | Refuse to write (500) unless the existing file reads and parses. |
| F7 | Staging dirs, downloads | Killed run leaves files in `upload-staging`; gotohp uploads the whole dir next run, so stale or half-written files reach Google. Downloads write straight to the final path. | Staging dir emptied before use; downloads go to `*.part` then rename. |

### Network / API responses
| ID | Where | Failure | Fix |
|----|-------|---------|-----|
| N1 | `immich.CreateAlbum` | Generic retry re-POSTs after a timeout/5xx → duplicate albums. | One attempt; on an uncertain failure, list albums and adopt the one just created. |
| N2 | `resolveAlbumID` | Album list fetch failed (or was fetched with the primary key for another user's album) → new album created every cycle. | Per-account album list per cycle; no create when the list is unavailable; same-name creates serialized. |
| N3 | Albums mapped to another Immich account | Uploads, album adds, live-photo links and descriptions used the primary key: assets landed in the wrong library and the album add failed every cycle. Dedup state/index were shared across users. | Per-account client for every call, per-account asset index, per-account state namespace. |
| N4 | `immich.uploadWithRetry` | Lost response → retry returns "duplicate" → treated as pre-existing: description never written, counted as skipped. | A duplicate after an uncertain attempt is reported as our own upload. |
| N5 | `SearchAssets` pagination | Legacy loop never stops if the server ignores `page` (unbounded memory); cursor loop can repeat 10k pages. | Stop when a page adds nothing new or the cursor repeats. |
| N6 | Google `=d` download | 200 with an HTML/JSON interstitial is uploaded as `.jpg` and recorded in state → junk asset, real photo never retried. | Reject markup/empty payloads as download errors. |
| N7 | Scraper pagination | Page fetch error → partial album reported as success. | Album reported failed (items already imported stay), so notifications fire. |
| N8 | `gphotosweb.AlbumMediaKeys` | `null`/short response, unparsable items or the page cap → empty/partial set → re-upload check re-uploads everything. | Strict: any of those is an error, which skips the check. |
| N9 | `gphotosweb.ListAlbums` / `ListAlbumItems` | Page cap silently truncates → discovery baseline misses albums (old ones auto-added later), private import incomplete. | Error when the cap is hit with pages left. |
| N10 | Backward upload | "Imported from Google" guard is only the in-memory dedup state; after a crash, imported assets can be uploaded back to Google. | Also skip assets named `gp_*` (this tool's naming). |

### Restarts / interrupted runs
| ID | Where | Failure | Fix |
|----|-------|---------|-----|
| R1 | Public album sync | Dedup state saved only at album end; a kill mid-album loses it. | Save at every incremental album flush. |
| R2 | Private import | Cancel returns before `State.Save` → whole run redone. | Deferred save + periodic save. |
| R3 | App reload / shutdown | Private-import job runs on `context.Background()` and outlives the app; old and new app instances hold separate in-memory states for the same file → last writer wins. Same for the upload state. | Process-wide state registry per file; private import gets the app context; `App.Shutdown` cancels and waits, then flushes. |
| R4 | Description queue | In memory only; lost on restart, and the retry sees the asset as existing and never writes it. | Persisted pending queue (`data/pending-descriptions.json`). |
| R5 | Backward upload | Whole album in one gotohp run under a 1 h timeout; any interruption loses every result, and albums that need > 1 h never finish. | Batches of 100 assets, state saved per batch. |
| R6 | Private import | Scheduled run and Private tab can import the same album at once and delete each other's staging files. | Per-album lock. |
| R7 | Live config apply | Concurrent `applyConfig` goroutines can apply an older read after a newer one. | Serialized. |
| R8 | Backward upload guard | `running` map per service instance; after a reload two instances can upload the same album. | Process-wide guard. |
| R9 | Shutdown logging | `main` returned without draining the log pipe, so the last lines (including a failed state save) never reached the container log. | Drain on every return, as `fatalf` already did. |
| R10 | Stop timeout | Docker/Podman send SIGKILL 10 s after SIGTERM, often before an upload or import has saved. | `stop_grace_period: 50s` / `--stop-timeout=50`. |

### Environment variables
| ID | Failure | Fix |
|----|---------|-----|
| V1 | `IMMICH_API_KEY` silently ignored once accounts exist (docs say it overrides). | Applied to the default import account after defaults. |
| V2 | Missing `config.json` + env vars → config without defaults (gotohp paths, ntfy URL, threads). | Same normalization path as a file. |
| V3 | `DISABLE_WEBUI` only matches exact `true`; `1`/`TRUE` leave the UI on. | `strconv.ParseBool`; invalid values are an error at startup. |
| V4 | `os.Pipe` error ignored → nil stdout → crash. | Fall back to the real stdout. |

### Timestamps / time zones
No defect found: upload times are RFC 3339 with offset, scraped/web times are absolute (`UnixMilli`), schedules use
monotonic time, persisted times are RFC 3339. Documented in the PR, no change.

## Out of scope / not fixable here
- gotohp `--pair-live-photos` reports an already-uploaded Live Photo as *skipped* without a media key; an interrupted
  run can leave that pair out of an owned album until a browser session is connected. Needs a gotohp change.

## Podman
`podman/gphotos2immich.container`: rootless Quadlet equivalent of `docker-compose.yml` (UID 1000 via `UserNS=keep-id`,
read-only root, `cap_drop ALL`, no-new-privileges, tmpfs `/tmp`, localhost port, same env, health check, restart,
stop timeout via `PodmanArgs=--stop-timeout=50` so it also loads on Podman 4.x, where `StopTimeout=` is rejected).
Checked with `quadlet -dryrun -user` (Podman 4.9.3).

---

# Plan: idle log heartbeat

- Trigger: nothing written to the log for 1 h. Every line passes through the stdout pipe in `main`, so the timer resets there.
- Line: `time=… msg="Heartbeat" quiet_for=…`, plus time and countdown for each active schedule: album sync, backward upload check, album discovery scan. `next_check=none` when nothing is scheduled.
- New `pkg/heartbeat`; `NextSync` / `NextCheck` / `NextScan` accessors on app, syncback, discovery.
- No new config option.

## Configurable log heartbeat (Dec 2026)

`LOG_HEARTBEAT_MINUTES` (default 60, 0 = off) replaces the fixed 1 h quiet period. Non-integers stop startup.

---

# Plan: boundary audit, second pass (Dec 2026)

Same scope as the first audit. Its fixes were checked and hold; these are the gaps it left. "Loss" = silent data loss,
"Crash" = process death or a permanent hang, "Dup" = repeated work.

| ID | Kind | Where | Failure | Fix |
|----|------|-------|---------|-----|
| **Files** | | | | |
| S1 | Loss | `app.processAlbum`, private import | Dedup state saved before the description queue; a kill in between marks the item done and drops its description for good. | Queue is always saved first. |
| S2 | Loss | `pending-descriptions.json` | Unreadable (not corrupt) file was overwritten by the next save. | Saving is blocked, as for the other state files. |
| S3 | Loss | `album-discovery.json` | A corrupt file failed every later scan; discovery was off for good. | Moved aside; new baseline that adds nothing. |
| S4 | Dup | `fsutil.WriteFileAtomic` | A kill leaves its temp file; they pile up. | Removed at startup when older than 1 h. |
| S5 | Crash/Dup | Upload staging | Immich file name used as a path: `/` leaves the staging directory, more than 255 bytes fails on every run. | Name reduced to one bounded path element. |
| S6 | Loss | `POST /api/config` | A partial body reset every omitted field, including the album list; `null` emptied the config. | Omitted fields keep their value; non-objects get a 400. |
| **Network** | | | | |
| S7 | Loss | `AddAssetsToAlbum` | Immich answers 200 with per-asset errors; they were ignored. Private import recorded such items as done. | Results are read; `AlbumAddError`. |
| S8 | Loss | `processAlbum` | A failed incremental album add was dropped and the album reported as successful. | Batch is sent again with the next flush; album fails if it never succeeds. |
| S9 | Loss | Live and motion photos, import | A failed fetch or upload of the video imported the still alone; the item is then never revisited. | Transient failure fails the item (3 syncs, then the still alone). |
| S10 | Loss | Live Photos, upload to Google | Same in the other direction. | Pair waits; still alone only when Immich says the video is gone. |
| S11 | Dup | `immich.Client` upload | 120 s limit included sending the body: a large video never finished and restarted 4 times per sync. | No total limit; ends after 2 min without progress. |
| S12 | Dup | `gphotosweb` download | Same with 2 min. | Same. |
| S13 | Crash | All downloads | No read timeout: a silent connection blocked the sync loop forever. | `pkg/stall` watchdog. |
| S14 | Crash | Album videos | Read into memory; several large ones get the container OOM-killed, and it meets them again after the restart. | Streamed to `import-staging/`. |
| S15 | Dup | Immich upload | A 4xx was retried 3 times with the whole file. | Only timeouts, 429 and 5xx are retried. |
| S16 | Dup | `skipVideos` | Every video was downloaded on every sync, then skipped. | Skipped before the download. |
| S17 | Loss | Album scraper | Changed page format looked like an empty album, reported as success. An empty last page was reported as a failure on every sync; a repeated page token fetched 500 pages. | Unknown format is an error; pagination end and stalls are told apart. |
| S18 | Crash | Google client | Unlimited redirects; `Retry-After` of any length was slept through. | 20 redirects; more than 5 min fails the request. |
| S19 | Loss | `gphotosweb` RPC | A refused call (null data plus status) counted as success, so a refused album add was recorded as added. | Status is read. |
| S20 | Loss | `ListAlbums`, `ListAlbumItems` | Malformed answers returned a short or empty list as complete; as discovery baseline this later auto-adds the missing albums. | Errors; single unreadable items are reported after importing the rest. |
| S21 | Loss | Private download | A 200 with no body was imported as a 0-byte file. A failed metadata call gave a made-up name and date. | Both are errors. |
| S22 | Loss | Private import | Known items were never added to a new or recreated Immich album; descriptions were sent only with the upload, which Immich v3 ignores. | Known items are re-added (idempotent); descriptions go through the queue. |
| S23 | Loss | gotohp results | Failure without a message, or success without a media key for a shared album, counted as uploaded and added. | Both are failures. |
| S24 | Dup | Skipped Live Photos | Original downloaded from Immich again every 15 min. | Retried once a day. |
| S25 | Loss | Upload routing | Owner lookup failed: photo went to the fallback Google account. | Waits for the next run. |
| S26 | Loss | Asset index | Index cut short by a pagination quirk was treated as complete; missing assets counted as deleted. | Marked truncated; absence proves nothing. |
| S27 | Crash | Immich listings | One asset with a date Go cannot parse failed the whole library or album listing. | Lenient date. |
| S28 | Loss | Preflight | A timeout or 5xx blocked albums like a rejected key. | Warning only. |
| S29 | Loss | Preflight | Blocked albums stayed blocked until a config change or restart, even after new cookies. | Checked again when due. |
| S30 | Dup/Loss | Descriptions | Failed updates waited for a restart; updates for deleted assets (Immich answers 400) were retried forever. | Retried each sync; 400 is final. |
| **Time** | | | | |
| S31 | Loss | `extractTimestamp` | Dates before 2000 were ignored and replaced by the upload date (scanned photos). | The item's own date is accepted from 1850. |
| **Environment** | | | | |
| S32 | Loss | `WEBUI_PASSWORD_FILE` | An empty file turned the login off. | Startup error. |
| S33 | Crash | `PORT` | An invalid value fell back to 8080: healthy but unreachable. | Startup error. |
| S34 | Loss | `TZ` | An unknown zone silently means UTC. | Warning. |
| **Restarts** | | | | |
| S35 | Crash | `main` | After a failed start (for example a 404 from a proxy that is still booting) the app waited for a config change forever. | Retries every 5 min. |
| S36 | Loss | `syncback` | The primary browser session was only found after someone opened the Web UI, so scheduled shared-album uploads failed after a restart. | Account is read before the upload. |
| S37 | Dup | Manual upload | Closing the tab or a proxy timeout killed it. | Detached from the request. |
| S38 | Dup | Sync loop | Two entries with one link and different intervals synced in an endless loop. | Intervals compared per link. |
| S39 | Crash | Item workers | A panic on one item restarts the process, which meets it again. | Fails the item only. |

Also: account changes from the Web UI are serialized (two at once could drop one).

## Known and accepted

- Notifications are at-least-once: a lost response can repeat one.
- A photo item whose `=dv` stream is a video without Apple tags is still imported as that video (upstream behavior; no
  sample of a real photo that hits it).
- A restart syncs every album at once. Nothing is downloaded twice, but each album is read again.

## Rust port

Not worth it. See the PR for the reasoning.

---

# Plan: boundary audit, third pass (Dec 2026)

Same scope. Each row was reproduced with a failing test on v1.1.1 first (`*boundary3_test.go`, `retry_test.go`,
`schedule_test.go`, `restore_test.go`); undoing the fix makes a test fail again.

| ID | Kind | Where | Failure | Fix |
|----|------|-------|---------|-----|
| **Network** | | | | |
| U16 | Leak/Loss | `immich.Client`, ntfy | A redirect to another host got the `x-api-key` header (net/http only drops `Authorization`). A PUT or POST answered with 301/302/303 was repeated as a GET: descriptions, live-photo links and ntfy messages counted as sent and were lost. | Only redirects that keep method, host and TLS are followed; others are errors naming the address to use. 307/308 still work. |
| U2 | Loss | Sync loop, discovery | One short outage cost a whole interval (12 or 24 h). | Retry after 15 min, 1 h, 4 h, capped at the interval. |
| U4 | Loss | `upload.finishPendingAdds` | One photo that Google refuses to add (deleted after its upload) stopped every later run of that album. | Added one by one; the refused one is set aside for a day. |
| U9 | Silent/Dup | Backward upload, sync loop | A run that failed before its first file (expired browser session) was only logged. Other failures were notified every 15 min, and a container stop during a sync counted as one. | All failures notify, the same one once a day until it works; shutdowns don't. |
| U11 | Loss | Motion video | Connection cut within the first 12 bytes meant "no video": still imported alone. | Temporary failure, retried. |
| U12 | Silent | Album scraper | Unreadable items after the first page, and items without an ID, dropped without a trace. | Counted, logged, on the Activity page. |
| U13 | Loss | Private import | Metadata answer without a record: made-up name and date. | Error, retried. |
| **Files** | | | | |
| U10 | Loss | `config.json`, bind mount | An in-place write that fails (disk full) left the file truncated; the next save or album add started from an empty file and dropped keys and accounts. | Old content is put back; an empty file with a pending journal is never replaced. |
| U17 | Crash | `AddAlbumsToConfig` | `null` in `config.json`: panic in the discovery goroutine. | Treated as empty. |
| U8 | Loss | Shutdown, `saveProgress` | Dedup state saved before the description queue, or although the queue could not be written. | One function, queue first, state only if that worked. |
| U14 | Leak | Staging | Files of a killed run stayed forever when that album was removed. | Cleared once at process start. |
| **State** | | | | |
| U1 | Dup | `resolveAlbumID` | Album renamed in Google or Immich: second Immich album with every photo in it. | Album remembered by ID (`album:` keys in `sync-state.json`). |
| U3 | Loss | Upload | Another Google album linked to an Immich album stayed empty, since everything counted as uploaded. | Change of key and link moves the photos to the new album. |
| U18 | Loss | `immichAccountId` | Album of a deleted account was imported into the main user's library. | Album fails with a message. |
| **Interrupted runs** | | | | |
| U5 | Loss | Private import | Upload worked, album add failed: next run gets "duplicate" and never writes the description. | Queued right after the upload. |
| U6 | Loss | Public import | Killed between upload and save (up to 10% of an album): description never written. | Unrecorded asset without a description gets it. |
| U7 | Loss | Description worker | Written after 30 s even if the metadata extraction was still queued, which then overwrote it. | Put back in the queue for up to an hour. |
| U15 | Dup | Discovery | Every restart listed the whole Google library, although the last scan was stored. | Schedule continues. |

Also: error texts hold at most 500 bytes of a reply, notifications 1,500 bytes.

Not changed: the entries under "Known and accepted" above, and

- the schedule runs on the monotonic clock, so time a host spends suspended delays the next sync;
- without a configured `albumName`, a page whose title can't be read still syncs into "Google Photos Album" the first time.

---

# Plan: Immich API by version (Dec 2026)

Immich 5 is to drop `PUT` for updates and the flat search fields with page numbers. Checked against the OpenAPI specs
and server source of 2.7.5 to 4.0.0. Everything else this app calls is stable in all of them.

- `pkg/immich/api.go`: version read from `server/version`; before 3.2 old API, from 3.2 new API. State is shared per
  server, since some callers make a client per request.
- The answer has the last word: `nextCursor` is there from 3.2 on, also as `null`. An answer in the other form is dropped
  and the other search is used. A refused method is tried with the other one.
- Version and API are logged when new, with a note below version 4.

Bugs found on the way:

| ID | Kind | Where | Failure | Fix |
|----|------|-------|---------|-----|
| V1 | Loss | `assetGone` | Immich answers `404 Cannot PUT ...` for unknown routes and to everything in maintenance mode. Read as "asset deleted", so queued descriptions were dropped. | Such a 404 keeps the update queued. |
| V2 | Loss | Live Photo upload, motion video | Same 404 for the video: the still was uploaded alone for good. | Retried as a pair. |
| V3 | Dup | `SearchAssets` | When the new search failed, the `deviceId` search was used. Immich 5 would ignore its fields: an incomplete index that looks complete, so photos are imported again. | Only used when Immich is older than 3.2. |
| V4 | Leak | `ListAlbumAssets` | Immich 5 would ignore the flat `albumIds`: the whole library looks like the album and is uploaded to Google. | `filter`, without trashed assets. |

---

# Plan: fourth audit, against v1.14.8 of the original (Dec 28, 2026)

The original released v1.14.6 to v1.14.8 after the fork split off. Each of its fixes was checked here first; its code was
not merged. Uploader behavior was checked by running gotohp's own pairing code, Immich's in its source (4.0.0-rc.0).

| ID | Kind | Where | Failure | Fix |
|----|------|-------|---------|-----|
| W1 | Loss | `downloadMedia` | A Live Photo whose video has no Apple markers counted as a video: the photo was never imported. | The album data says it is a photo; its video is the motion part. |
| W2 | Wrong | Uploads to Immich | A file without a time zone (every video without a location) is shown at its UTC time. | Google's offset is written after extraction, only if Immich shows exactly the UTC time. |
| W3 | Wrong | `resolveAlbumID` | Since version 3, `GET /albums` lists albums of other users too. One with the right name got the photos. | Name match only among the user's own. |
| W4 | Dup | Upload to Google | gotohp can't pair the clip of an Android motion photo and sent it as its own item; its result could replace the photo's in the state and the album. | Unpairable clips aren't staged; a lone clip's result is ignored. |
| W5 | Loss | Upload to Google | gotohp skips a Live Photo half without the other, so "still only" was never sent. | `--upload-incomplete-live-photos`. |
| W6 | Forge | `logfmt.PrefixWriter` | An album name with a line break could fake a log line. (`slog` quotes them.) | One line per message. |
| W7 | CSRF | `GET /api/sync` | Another website could start a sync. | Refused when the browser says so. |

Not taken from the original: `--ignore-apple-metadata`, which pairs by file name. gotohp then skips every photo that has no
clip, because it takes it for an incomplete pair.

---

# Plan: v1.2.0, two features of the original (Dec 28, 2026)

- **Repair times** (`repairTimes`). W2 only helps new imports. The asset lists read by every sync already hold the shown
  time and the time zone, so items at their UTC time are found without a request each. They are read again before the
  write, in case the date was changed in Immich meanwhile. Off by default; the log says how many need it.
- **Reuse originals** (`reuseExistingFiles`). Google's album data has the SHA-1 of the uploaded file (4th field). Immich
  is asked for it (`assets/bulk-upload-check`) before the download. Off by default: whether the hash changes when a photo
  is edited in Google Photos is not known, and an edit would be lost silently.

| ID | Kind | Where | Failure | Fix |
|----|------|-------|---------|-----|
| X1 | Waste | `processItem`, `dedupMode=repair` | A photo Immich had under its own name isn't in the index of `gp_` files, so it counted as deleted and was downloaded again by every sync. | An asset that is in the album is there. |

---

# Plan: v1.3.0, session alert and preview (Dec 30, 2026)

- **Session alert** (`pkg/app/sessions.go`). The preflight checks see an expired session only at the start and after a
  config change. Now the saved cookies are tried every 6 hours, only while the alert is on. Two refusals a minute apart
  make one message; a timeout makes none; a reminder follows every week.
- **Preview** (`pkg/app/preview.go`). The decision on one item moved out of `processItem` into `planItem`
  (`pkg/app/plan.go`), which writes and requests nothing. The sync acts on it and the preview counts it, so they can't
  drift apart. Whatever can't be read is an error: an empty list would show everything as new.
- A new album syncs as soon as it is saved, so the preview takes a link that is not in the list yet.
