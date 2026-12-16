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
