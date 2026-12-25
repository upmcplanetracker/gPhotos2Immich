# gPhotos2Immich (fork)

Syncs Google Photos albums into [Immich](https://immich.app) on a schedule. It can also upload new Immich additions back to Google Photos and import private albums through a browser session.

> Personal fork of [warreth/gPhotos2Immich](https://github.com/warreth/gPhotos2Immich). Thanks to warreth and its contributors for the app itself. For the original project, its documentation and support, go upstream.

> [!WARNING]
> **AI-written code.** The changes in this fork were coded with [Claude](https://claude.ai) (Anthropic's AI assistant) and reviewed by the fork's maintainer.

## Quick start

Image: `ghcr.io/upmcplanetracker/gphotos2immich:latest` (`linux/amd64` only).

1. Create the config and data folders:

   ```bash
   mkdir -p ~/gphotos2immich/data
   [ -f ~/gphotos2immich/config.json ] || echo '{"googlePhotos": []}' > ~/gphotos2immich/config.json
   chmod 600 ~/gphotos2immich/config.json   # it will hold your Immich API keys
   ```

2. Start it with [docker-compose.yml](docker-compose.yml) or the rootless Podman Quadlet unit [podman/gphotos2immich.container](podman/gphotos2immich.container) (same settings; install steps in [docs/SETUP.md](docs/SETUP.md#podman-quadlet-rootless)).
3. Open the Web UI on port 8080, connect Immich, add an account with browser cookies for `photos.google.com`, and use **Albums → Choose from Google Photos**.

> [!IMPORTANT]
> The Web UI needs a password, because it holds Immich API keys and Google session cookies. Put `WEBUI_PASSWORD=...` in `.env` for Compose; the Quadlet uses a Podman secret ([setup](docs/SETUP.md#podman-quadlet-rootless)). Log in as `admin`.

> [!NOTE]
> Known limitation: if a Google Photos upload is interrupted, a Live Photo already sent can be reported by gotohp as skipped and left out of an album you own until a browser session is connected for that account.

## Documentation

- **[CHANGELOG.md](CHANGELOG.md)**: breaking changes and security fixes
- **[CONFIGURATION.md](CONFIGURATION.md)**: every option, environment variables, data files and crash safety, accounts and import owners, the album picker and auto-add, Google Photos upload, private albums, notifications and HTTP endpoints
- **[docs/SETUP.md](docs/SETUP.md)**: [changes from original repo](docs/SETUP.md#changes-from-original-repo), Quadlet install, troubleshooting, logging and releasing
- [home-assistant.yaml](home-assistant.yaml): Home Assistant example

## License

[AGPL-3.0](LICENSE), for both the original code (© warreth and contributors) and the changes made here since December 2026. The AGPL requires a fork to keep the same license, and anyone who runs a modified copy for other people must offer them its source. The image also contains [gotohp](https://github.com/xob0t/gotohp) (MIT, © xob0t).

## Hobby project

I'm a hobbyist. This isn't meant for sale, and I never intend to make money from this fork. No thanks needed: I'm not doing this for attention.
