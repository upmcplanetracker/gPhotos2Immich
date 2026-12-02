# gPhotos2Immich (fork)

> **This is a personal fork** of [warreth/gPhotos2Immich](https://github.com/warreth/gPhotos2Immich).
> The changes in this fork were coded with [Claude](https://claude.ai) (Anthropic's AI assistant) and reviewed by the fork's maintainer.
> For the original project, its documentation, and support, go upstream. Credit for the app itself belongs to warreth and its contributors.

Syncs Google Photos albums into [Immich](https://immich.app) on a schedule. It can also upload new Immich additions back to Google Photos and import private albums through a browser session.

## What this fork changes

- **Album picker.** Choose albums from your Google account (owned and shared) instead of pasting share links. Albums without a share link sync on a schedule as *private albums* through the account's browser session, and originals are downloaded.
- **Auto-add new albums (optional).** Watches a Google account and adds new albums that have a share link to the sync list. The first scan records a baseline, and removed albums stay removed.
- **Hardening.**
  - Optional Web UI password (`WEBUI_PASSWORD` / `WEBUI_PASSWORD_FILE`) and a bind address (`LISTEN_ADDR`).
  - Request timeouts, body limits, cross-site request blocking and security headers.
  - Runs as UID 1000 with no root entrypoint, works with a read-only root filesystem and all capabilities dropped, and has a built-in health check.
- **amd64-only image** at `ghcr.io/upmcplanetracker/gphotos2immich`. CI is trimmed to the Docker build plus Dependabot.

## Quick start

### Podman Quadlet (rootless)

`~/.config/containers/systemd/gphotos2immich.container`:

```ini
[Unit]
Description=gPhotos2Immich

[Container]
Image=ghcr.io/upmcplanetracker/gphotos2immich:latest
ContainerName=gphotos2immich
UserNS=keep-id:uid=1000,gid=1000
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
PublishPort=127.0.0.1:8080:8080
Environment=TZ=America/New_York
Secret=gphotos2immich-webui,type=mount,target=/run/secrets/webui_password
Environment=WEBUI_PASSWORD_FILE=/run/secrets/webui_password
Volume=%h/gphotos2immich/config.json:/app/config.json:Z
Volume=%h/gphotos2immich/data:/app/data:Z
HealthCmd=gphotos2immich healthcheck
HealthInterval=30s
HealthStartPeriod=30s

[Service]
Restart=always

[Install]
WantedBy=default.target
```

```bash
mkdir -p ~/gphotos2immich/data && echo '{"googlePhotos": []}' > ~/gphotos2immich/config.json
printf '%s' 'choose-a-password' | podman secret create gphotos2immich-webui -
systemctl --user daemon-reload && systemctl --user start gphotos2immich
```

### Docker Compose

See [docker-compose.yml](docker-compose.yml). It uses the same read-only, no-capabilities setup.

Then open the Web UI on port 8080, connect Immich, add an account with browser cookies for `photos.google.com`, and use **Albums → Choose from Google Photos**.

## Environment

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | Web UI port |
| `LISTEN_ADDR` | all interfaces | Bind address for the Web UI |
| `WEBUI_PASSWORD` / `WEBUI_PASSWORD_FILE` | none | Enables Basic auth (user `WEBUI_USER`, default `admin`) |
| `DISABLE_WEBUI` | `false` | Run headless from `config.json` |
| `IMMICH_API_URL` / `IMMICH_API_KEY` | none | Override the Immich connection in `config.json` |
| `LOG_SECRETS` | redacted | `show` disables log redaction while debugging |

**Without a password the Web UI is open to anyone who can reach it.** It holds Immich API keys and Google session cookies, so set a password or bind it to localhost.

## Documentation

[CONFIGURATION.md](CONFIGURATION.md) covers every option, the album picker and auto-add, the upload direction, private albums, notifications, and the HTTP endpoints. [home-assistant.yaml](home-assistant.yaml) has a Home Assistant example.

## Development

```bash
go vet ./...
go test ./...
docker build -t gphotos2immich .
```

## License

AGPL-3.0, same as upstream. See [LICENSE](LICENSE).
