# Changelog

Breaking changes and security fixes, newest first. For everything else, see the [releases](https://github.com/upmcplanetracker/gPhotos2Immich/releases).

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
