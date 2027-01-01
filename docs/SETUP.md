# gPhotos2Immich: setup and reference

Install, troubleshooting, logging and release notes. Every config option is in [CONFIGURATION.md](../CONFIGURATION.md). [Back to the README](../README.md).

## Changes from original repo

Compared on **December 31, 2026** with [warreth/gPhotos2Immich](https://github.com/warreth/gPhotos2Immich) at `4497650` (December 27, 2026, v1.14.8). The fork's version is **v1.3.3**; the two number their versions separately. This fork started from v1.14.5 (`71a31bd`) in December 2026 and doesn't merge from the original. Every Monday, [a workflow](../.github/workflows/upstream.yml) opens an issue here if the original has changed since. After comparing, update this section and `COMPARED` in that file.

Both are licensed under AGPL-3.0, which requires a fork to keep the same license. The Web UI links to this fork's source code in its footer, because the AGPL requires a modified version to offer it to its users. If you change the code yourself, point that link in `pkg/web/index.html` at your own copy.

**Only in the original:** downloads that go to disk when memory runs short (here only videos do), and a few Web UI additions. The fixes of v1.14.6 to v1.14.8 were already here or are in v1.1.9.

**In both, but different:**

- **Times of earlier imports.** The original's Web UI offers to correct them with a button. Here it is a setting (`repairTimes`), applied by each sync, also to scheduled private albums, and only where Immich shows exactly the UTC time.
- **Photos already in Immich.** Both can recognize the original by its checksum before downloading. The original always does, but only for files it knows from the album or its own imports. Here it is a setting (`reuseExistingFiles`, off by default because edits made in Google Photos may be missing), and the whole library is checked.

**Only in this fork:**

- **Album picker.** Choose albums from your Google account (owned and shared) instead of pasting share links. Albums without a share link sync on a schedule as *private albums* through the account's browser session, and originals are downloaded. The original can import a private album by hand, but not on a schedule.
- **Auto-add new albums (optional).** Watches a Google account and adds new albums that have a share link to the sync list. The first scan records a baseline, and removed albums stay removed.
- **Preview.** Shows what a sync of an album would download, before you add it or at any time. See [Preview a sync](../CONFIGURATION.md#preview-a-sync).
- **Alert when a Google session expires**, separate from failed syncs. See [Notifications](../CONFIGURATION.md#notifications).
- **Hardening.**
  - The Web UI needs a password (`WEBUI_PASSWORD_FILE` / `WEBUI_PASSWORD`), unless `WEBUI_ALLOW_NO_PASSWORD=true`. The original's has none. `LISTEN_ADDR` sets the bind address.
  - Failed logins are logged with the username and IP, and an IP is locked out after 5 wrong logins (`WEBUI_LOGIN_MAX_FAILURES`, `WEBUI_LOGIN_LOCKOUT`, `WEBUI_TRUSTED_PROXIES`).
  - Request timeouts, body limits and security headers. (Both block cross-site requests.)
  - Stored Immich API keys and the ntfy token are never sent to the browser. The original's `/api/config` returns `config.json` as it is, keys included.
  - Album names can't fake log lines or send control codes to the terminal.
  - The Immich API key isn't forwarded when the Immich address redirects to another host.
  - Runs as UID 1000 with no root entrypoint, works with a read-only root filesystem and all capabilities dropped, and has a built-in health check.
- **Crash safety.** State files are written atomically and flushed; damaged ones are moved aside instead of overwritten; interrupted imports, private imports and Google uploads resume instead of starting over; a `config.json` write cut short by a restart is finished on the next start; album creation never makes duplicates after a timeout or a failed album listing. Details in [Data files and crash safety](../CONFIGURATION.md#data-files-and-crash-safety).
- **File types.** JPEG XL, TIFF, BMP and DNG photos from Google get the right extension; the original stores every type it doesn't know as `.jpg`. In the other direction, files Google Photos doesn't take (JPEG XL, PSD, SVG, some raw formats) are left out with a log line, and `GOOGLE_EXTRA_FORMATS` can add a type once Google takes it. The original downloads them again on every run and counts them as failed.
- **Motion photos to Google.** The clip of an Android motion photo isn't sent as a separate video next to the photo, which already contains it.
- **Immich API by version.** The app reads Immich's version and uses the matching API, ready for Immich 5 (see [Immich versions](../CONFIGURATION.md#immich-versions)). The original also searches by version, but updates assets with `PUT` and lists an album's photos with search fields that Immich 5 is to drop.
- **Retries.** Failed albums are tried again after minutes instead of a whole sync interval, and stalled transfers are cut off.
- **Logs.** An optional heartbeat line, and the account behind each album.
- **Preflight checks.** At startup, after config changes and from a dashboard button, the app checks every Immich key (and that it belongs to the right user), key permissions, each Google browser session, every shared album link and ntfy. A failed check skips only the albums that depend on it.
- **amd64-only image** at `ghcr.io/upmcplanetracker/gphotos2immich`. CI runs format, vet, race tests and govulncheck; Dependabot updates the dependencies and the base images, which are pinned to a digest.
  There is no arm64 image because the bundled Immich → Google Photos uploader, [gotohp](https://github.com/xob0t/gotohp), is only published for amd64 on Linux. This image builds it from source, but I have no arm64 hardware to test that. If you run arm64 and are willing to test, open an issue.
- **Left out:** the root entrypoint that fixes file ownership. Make `config.json` and `data` writable for UID 1000 yourself; if `data` isn't, the log says so at startup.

## Install

### Podman Quadlet (rootless)

The repository ships the unit as [podman/gphotos2immich.container](../podman/gphotos2immich.container). It has the same settings as [docker-compose.yml](../docker-compose.yml): UID/GID 1000 through `UserNS=keep-id`, read-only root filesystem, all capabilities dropped, `no-new-privileges`, a 16 MB `/tmp`, the port on `127.0.0.1` only, the health check and a 50-second stop timeout so a running import or upload can save its progress. Copy it into place:

```bash
mkdir -p ~/.config/containers/systemd
curl -fsSL -o ~/.config/containers/systemd/gphotos2immich.container \
  https://raw.githubusercontent.com/upmcplanetracker/gPhotos2Immich/master/podman/gphotos2immich.container
```

Then edit it: set `Environment=TZ=` to your time zone. The unit expects the password secret from step 2. Settings beyond the compose file, such as `Network=` or another host port, go under `[Container]` as well. The unit also loads on Podman 4.x (the stop timeout uses `PodmanArgs=--stop-timeout=50` rather than `StopTimeout=`).

The unit is named after the file: `gphotos2immich.container` becomes `gphotos2immich.service`. If you name the file differently, use that name in the commands below.

**1. Create the config and data folders.** This skips `config.json` if it already exists:

```bash
mkdir -p ~/gphotos2immich/data
[ -f ~/gphotos2immich/config.json ] || echo '{"googlePhotos": []}' > ~/gphotos2immich/config.json
chmod 600 ~/gphotos2immich/config.json    # it will hold your Immich API keys
```

**2. Create the Web UI password as a Podman secret.** You don't write a secret file yourself. `Secret=` in the unit refers to a Podman secret, which Podman mounts at `/run/secrets/webui_password` when the container starts. The prompt below keeps the password out of your shell history:

```bash
read -rsp 'WebUI password: ' pw; echo
printf '%s' "$pw" | podman secret create gphotos2immich-webui -
unset pw
podman secret ls    # confirm gphotos2immich-webui is listed
```

**3. Start the service:**

```bash
systemctl --user daemon-reload
systemctl --user start gphotos2immich
journalctl --user -u gphotos2immich -n 30
```

When the password loads, the log shows `Config Web UI running on http://:8080 (password protected)`.

**4. Log in.** Open `http://127.0.0.1:8080`. The browser asks for a username and a password:

- **Username:** `admin`. To change it, add `Environment=WEBUI_USER=yourname` under `[Container]`, then run `systemctl --user daemon-reload && systemctl --user restart gphotos2immich`.
- **Password:** the one you stored in step 2.

The example publishes the port on `127.0.0.1` only. To reach the UI from another machine, use `PublishPort=8080:8080`, or a different host port such as `PublishPort=8087:8080` if 8080 is taken, or put it behind a reverse proxy.

**Changing the password.** A running container keeps the old secret, so replace the secret and restart:

```bash
podman secret rm gphotos2immich-webui
read -rsp 'New password: ' pw; echo; printf '%s' "$pw" | podman secret create gphotos2immich-webui -; unset pw
systemctl --user restart gphotos2immich
```

### Troubleshooting

- **The service won't start, or exits right away.** Check whether another container with the same name or port is already running: `podman ps -a`. Stop or remove the old one (`podman rm -f gphotos2immich`) and start the service again.
- **"… is not writable" at startup.** The app runs, but can't remember what it synced. Fix the owner of the data folder on the host and restart:
  - Quadlet from this repository, or any setup with `keep-id:uid=1000,gid=1000`: the folder must belong to you, `sudo chown -R "$(id -u):$(id -g)" ~/gphotos2immich`
  - Docker, or rootful Podman: `sudo chown -R 1000:1000 config.json data`
- **Where the logs are.** `journalctl --user -u gphotos2immich` for the service, or `podman logs -f gphotos2immich` for the container.
- **"no password is set" at startup.** Create the secret from step 2, or see [CHANGELOG.md](../CHANGELOG.md) for the alternatives.
- **"no secret with name or id".** The secret from step 2 is missing. Check with `podman secret ls`.
- **Run it in the foreground.** Stop the service, then run the same settings by hand to see what goes wrong:

  ```bash
  systemctl --user stop gphotos2immich
  podman run --rm -it --name gphotos2immich-test \
    --userns keep-id:uid=1000,gid=1000 --read-only --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /tmp:size=16m --stop-timeout 50 \
    -p 127.0.0.1:8080:8080 -e TZ=America/New_York \
    --secret gphotos2immich-webui,type=mount,target=/run/secrets/webui_password \
    -e WEBUI_PASSWORD_FILE=/run/secrets/webui_password \
    -v "$HOME/gphotos2immich/config.json:/app/config.json:Z" \
    -v "$HOME/gphotos2immich/data:/app/data:Z" \
    ghcr.io/upmcplanetracker/gphotos2immich:latest
  ```

  If your unit uses `Network=`, `User=` or other options, add the matching `podman run` flags. To print the exact command Quadlet generates: `/usr/lib/systemd/system-generators/podman-system-generator --user --dryrun`.
- **To check the mounts from inside the container**, replace the last line of that command with:

  ```bash
    --entrypoint sh ghcr.io/upmcplanetracker/gphotos2immich:latest \
    -c 'id; ls -ln /run/secrets/ /app/config.json /app/data'
  ```

- **`*.corrupt-<time>` files in `data/`.** A state file could not be parsed at startup (for example after a disk problem), so it was moved aside and the app started fresh. The log line names the file. Keep it until the next sync has run, then delete it.
- **`config.json.pending.unapplied` in `data/`.** The last shutdown interrupted a Web UI save before it changed `config.json`. Your `config.json` was left as it was; the file holds the save that did not happen. Compare, then delete it.
- **"refusing to save the configuration" / HTTP 409 when saving.** `config.json` on disk is not valid JSON, and saving would drop everything the form does not send. Fix the file (or restore it from a backup) and save again.
- **"Invalid config" in the log.** This doesn't stop the app. It keeps the Web UI running and waits for you to fix the config there. A common cause is an account with an empty `id` or `immichUserId`.

### Docker Compose

See [docker-compose.yml](../docker-compose.yml). It uses the same read-only, no-capabilities setup.

Then open the Web UI on port 8080, connect Immich, add an account with browser cookies for `photos.google.com`, and use **Albums → Choose from Google Photos**.

## Logs

Logs go to the container output (`podman logs -f <container>` or `journalctl --user -u <service>`) and to the **Logs** page in the Web UI. API keys, email addresses and album share keys are redacted (see `LOG_SECRETS`).

Every line starts with the date, time and UTC offset of the container's time zone (set `TZ`, for example `TZ=America/New_York`). Album lines name the Immich account that imports the album, and each sync cycle ends with totals per account:

```
time=2026-12-02T11:40:45-05:00 msg="Syncing Google Photos Album" account="Jane Miller" album_ref=5de6eafe
time=2026-12-02T11:41:02-05:00 msg="Sync finished" account="Jane Miller" album_ref=5de6eafe added=33 skipped=403 failed=0 total=436
time=2026-12-02T11:41:30-05:00 msg="Sync totals" account="Jane Miller" albums=2 albums_failed=0 added=35 skipped=413 failed=0
time=2026-12-02T11:41:30-05:00 msg="Sync totals" account="Maria Miller" albums=1 albums_failed=0 added=5 skipped=120 failed=0
time=2026-12-02T11:41:30-05:00 msg="Sync cycle finished" accounts=2 albums=3 albums_failed=0 added=40 skipped=533 failed=0
```

`account` is the account's name from **Accounts & Users**. With no accounts configured it is the Immich user behind the main key.

**Normal logging (the default)** shows a few lines per album and sync: which album is syncing, how many photos it found, a `Sync finished added=… skipped=… failed=…` summary, the per-account totals and the next scheduled run. Preflight results, warnings, errors and failed Web UI logins are always logged.

**Heartbeat.** After `LOG_HEARTBEAT_MINUTES` (default `60`, `0` = off) with nothing logged, one line shows the app is alive, with the time of each scheduled job and how long until it runs. Jobs that are off are left out, a sync in progress shows `sync=running`, and `next_check=none` means nothing is scheduled.

```
time=2026-12-14T19:00:00-05:00 msg="Heartbeat" quiet_for=1h0m0s next_sync=2026-12-14T22:30:00-05:00 next_sync_in=3h30m0s next_album_scan=2026-12-15T00:00:00-05:00 next_album_scan_in=5h0m0s
```

**Debug logging** adds a line for every photo: `Asset already in album`, `Downloading item`, `Uploaded item`, dedup decisions and progress every 100 items. A 400-photo album then logs 400+ lines on every sync, even when nothing changed. Turn it on only while troubleshooting.

To switch it:

- **Web UI:** **Advanced → Diagnostics → Debug logging**. This applies immediately, no restart needed.
- **`config.json`:** set `"debug": false` (or `true`), then restart the container. Edits to the file are read at startup.

## Development

```bash
gofmt -l .
go vet ./...
go test -race ./...
docker build -t gphotos2immich .
```

### Releasing an image

Merges to `master` don't build an image. Pull requests and merges run `ci.yml` (gofmt, vet, race tests, govulncheck). To publish, push a version tag:

```bash
git tag v1.1.0 && git push origin v1.1.0
```

That builds `ghcr.io/upmcplanetracker/gphotos2immich` and tags it `1.1.0`, `latest` and the commit SHA. To rebuild without a new version, open **Actions → Build and publish Docker image (amd64) → Run workflow** on `master`, which updates `latest` and the SHA tag.
