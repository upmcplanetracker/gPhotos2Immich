# Changelog

Breaking changes and security fixes, newest first. For everything else, see the [releases](https://github.com/upmcplanetracker/gPhotos2Immich/releases).

## v1.3.3

No breaking changes, and the app works as before.

- The base images are pinned to a digest, so a new build can't pick up a changed one unnoticed. Dependabot proposes the updates.
- Dependabot waits a week before it proposes a new version, because hijacked releases are usually found within days. Security updates do not wait.

## v1.3.2

No breaking changes, and the app works as before.

- The weekly issue "The original has changed" no longer comes back after you closed it, just because a bot committed something to the original.
- The tests use made-up names and addresses.

## v1.3.1

No breaking changes, and the app works as before.

- Build: the GitHub workflows use `actions/setup-go` 7.1.0 (was 7.0.0).

## v1.3.0

No breaking changes.

**New**

- **Preview.** *Preview a link first* on the Albums page shows what a share link would bring before you add it, and each album has a *Preview sync* button. Nothing is changed. See [Preview a sync](CONFIGURATION.md#preview-a-sync).
- **Alert when a Google session expires** (`onSessionExpired`), through Immich or ntfy. Off by default. See [Notifications](CONFIGURATION.md#notifications).
- The startup checks also try the browser session that auto-add uses.

## v1.2.3

No breaking changes. Only the Podman Quadlet file changed.

**Fixed**

- Uncommenting `WEBUI_LOGIN_MAX_FAILURES` in `podman/gphotos2immich.container` kept the container from starting (`invalid variable: "="`), because Quadlet read the comment behind the value as more variables. Comments have lines of their own now. If you copied the file before, take out what follows a value on the same line.

## v1.2.2

No breaking changes, and the app works as before.

- Documentation: the `dataDir` option and the `/api/test-connection` endpoint were missing. Examples use made-up names. Compared with the original again: it has no newer version than v1.14.8.

## v1.2.1

No breaking changes, and the app works as before.

- A weekly Trivy scan of the dependencies and the image now runs on GitHub, so new vulnerabilities are noticed between releases.

## v1.2.0

No breaking changes. Photos and videos already imported or uploaded are only changed if you turn on `repairTimes`.

**New, both off by default** (Web UI: **Deduplication → Existing photos**)

- **Repair times** (`repairTimes`): corrects videos and photos imported before v1.1.9 that Immich shows some hours off. The log says how many need it. See [Time zones](CONFIGURATION.md#time-zones).
- **Use originals already in Immich** (`reuseExistingFiles`): if the original file is in Immich, for example from a phone backup, it goes into the album and no second copy is downloaded. See [Originals already in Immich](CONFIGURATION.md#originals-already-in-immich).

**Fixed**

- With `dedupMode` `repair`, photos that Immich already had under their own name were downloaded again by every sync.

## v1.1.9

No breaking changes. Photos and videos already imported or uploaded are not changed.

**Google Photos → Immich**

- **Live Photos could lose the photo.** Google removes Apple's markers from some of them. The clip was then taken for a video and imported alone. The photo is now kept, with its clip.
- **Videos showed the wrong hour, and evening ones the next day.** Video files hold UTC only. New imports get the time zone Google has for them. The file's own time zone, and dates changed in Immich, go first. Needs the `asset.update` permission.
- **An album of another user could get your photos.** Immich 3 and later also list albums shared with you, and one with the right name was used. Only your own are matched by name now. An album already in use stays; to import into someone else's, choose it in the Web UI.

**Immich → Google Photos**

- **Motion photos from Android phones** put their clip into the Google album as a separate video. Only the photo is sent now; it contains the clip.
- A Live Photo whose video is gone from Immich was skipped every day instead of being sent as a photo.

**Security**

- Album names and errors can no longer fake log lines or send control codes to the terminal.
- `GET /api/sync` and `/sync_now` refuse calls that a browser marks as coming from another website.

## v1.1.8

No breaking changes.

- New setting `GOOGLE_EXTRA_FORMATS`, e.g. `jxl`: sends file types to Google Photos that it isn't known to take yet. Off by default, see [file types](CONFIGURATION.md#file-types).

## v1.1.7

No breaking changes.

**Fixed**

- **Google Photos → Immich:** JPEG XL, TIFF, BMP and DNG photos were stored with the extension `.jpg`. New imports get the right one. Photos already in Immich keep their name and aren't imported again.
- **Immich → Google Photos:** files of a type Google Photos doesn't take, such as JPEG XL, PSD and SVG, were downloaded from Immich on every run and counted as failed. They are now left out, and the log says how many of which type.
- `.jfif`, `.jpe` and `.hif` files are now uploaded, as `.jpg` and `.heic`. They were left out before.
- The Docker base images get Dependabot updates again.

## v1.1.6

**Breaking**

- **The app no longer starts without a Web UI password.** Before you update, do one of these:
  - set `WEBUI_PASSWORD_FILE` or `WEBUI_PASSWORD` (user name `admin` unless `WEBUI_USER` is set), see [setup](docs/SETUP.md#podman-quadlet-rootless);
  - set `DISABLE_WEBUI=true` if you only use `config.json`;
  - set `WEBUI_ALLOW_NO_PASSWORD=true` to keep running it without a password.

  Once a password is set, anything that calls the app needs it too, such as Home Assistant (see [home-assistant.yaml](home-assistant.yaml)). The container health check doesn't.
- **The example Compose file and Quadlet expect the password.** Compose reads `WEBUI_PASSWORD` from `.env`, the Quadlet a Podman secret named `gphotos2immich-webui`.
- **`/api/config` and `/api/accounts` no longer return Immich API keys or the ntfy token.** They read `__stored__`. Sending `__stored__` back keeps the stored value. Only scripts that read keys from there are affected.

**Security**

- Up to v1.1.5, the Web UI sent every stored Immich API key and the ntfy token to the browser in clear text. **If it ever ran without a password where others could reach it, replace those keys.**
- A new `config.json` is created with mode 0600. Existing files keep their mode; run `chmod 600 config.json`.
