# Tasks

- [x] 0. Resolve open questions (see plan.md → Decisions)
- [x] 1. Config: `googleAlbumKey`, `source`, `ScheduleKey`, `IsPrivate`, `AlbumDiscoveryConfig`, `WebCookiesFileFor`, validation, tests
- [x] 2. App: schedule by `ScheduleKey`; `processPrivateAlbum` via `privateimport.Service`, tests
- [x] 3. Web: shared config writer `AddAlbumsToConfig` + lock shared with `saveConfig`; stale-UI merge + `removedAlbumKeys`; `albumDiscovery` merge, tests
- [x] 4. Web: `GET /api/google/library/albums`, `POST /api/google/library/add`, tests
- [x] 5. `pkg/discovery`: seen-state, baseline, add, tests
- [x] 6. main.go: factor `applyConfig`, wire discovery + library lister
- [x] 7. UI: picker modal, auto-add settings card, `removedAlbumKeys`, private album rows
- [x] 8. Hardening: auth, listen addr, timeouts/body limits/origin check/headers, `/healthz`, healthcheck subcommand, tests
- [x] 9. Container: Dockerfile + entrypoint + compose; config write fallback for read-only rootfs
- [x] 10. CI: drop pullfrog, amd64-only docker workflow, dependabot.yml
- [x] 11. Docs: slim README (fork notice), CONFIGURATION.md additions
- [x] 12. Verify: vet, tests, gofmt; review diff
- [x] 13. Branch, commit, PR

## Not verifiable here (needs Eric's environment)

- [ ] Docker image build: Docker Hub is blocked in the build sandbox, so CI runs the first real build.
- [ ] Picker against a real Google account (fake album list used in the headless-browser test).
- [ ] Scheduled private album import end to end.
- [ ] Discovery: baseline on first scan, then a new shared-link album gets added.
- [ ] Quadlet with `ReadOnly=true`, `DropCapability=ALL`, password secret, `HealthCmd`.

## Fix: fatal startup errors never reached the container log

- [x] `main.go`: replace `log.Fatalf` with `fatalf`, which closes the log pipe and waits for the reader to drain before `os.Exit(1)`. Before this, a fatal error (for example an unreadable `WEBUI_PASSWORD_FILE`) exited with an empty container log.
- [x] `main_test.go`: child-process test that runs `main` with a missing password file and checks the message is printed and the exit status is 1.

## Preflight checks, failed-login logging, login lockout

- [x] P1. `immich.Client.MyAPIKeyPermissions` (`GET api-keys/me`) + test
- [x] P2. `pkg/preflight`: runner, checks, report, blocked albums + tests
- [x] P3. `pkg/app`: run at start / on config update, skip blocked albums in the sync loop + tests
- [x] P4. `pkg/web`: `/api/preflight` GET/POST, `SetPreflight`, dashboard card + tests
- [x] P5. `pkg/web`: failed-login log, per-IP lockout, trusted proxies, env settings + tests
- [x] P6. `main.go` wiring
- [x] P7. Docs: README env table, CONFIGURATION.md sections
- [x] P8. Verify: gofmt, vet, tests, UI check in a headless browser; branch, commit, PR

### Not verifiable here (needs Eric's environment)

- [ ] `GET api-keys/me` against Eric's Immich version (older versions report "skipped").
- [ ] Google session check against real cookies.
- [ ] Which client IP rootless Podman passes through on `immich.network` (check `ip=` in a failed-login line).
