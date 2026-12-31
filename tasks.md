# Tasks: boundary hardening (see plan.md)

- [x] T1. `pkg/fsutil`: atomic write, quarantine, journaled replace + recovery, tests
- [x] T2. State stores: F1–F3, F4, R3 registry; tests
- [x] T3. Config: F5 journal/recovery, F6 strict web writers, V1, V2; tests
- [x] T4. Immich client: N1, N4, N5, F7 `.part` download; tests
- [x] T5. App sync loop: N2, N3, R1, R4, N7; tests
- [x] T6. Google: N6, N8, N9, F7 `.part` download; tests
- [x] T7. Private import: R2, R3 context, R6; tests
- [x] T8. Backward upload: F7 staging, N10, R5, R8; tests
- [x] T9. `main.go`: V3, V4, R7, config recovery, `App.Shutdown`
- [x] T10. `podman/gphotos2immich.container` + docs (README, CONFIGURATION.md, docs/SETUP.md)
- [x] T11. Verify: gofmt, vet, full tests, race tests; branch, commit, PR

### Not verifiable here (needs the real servers)

- [ ] Image build and a rootless run of `podman/gphotos2immich.container` on pihole1 (no registry access here; the unit was
      only checked with `quadlet -dryrun`).
- [ ] Multi-account import against real Immich: an album with an import owner lands in that user's library and album.
- [ ] Toolchain: tests ran on Go 1.24 with a temporary `go 1.24` modfile (Go 1.25 could not be downloaded here); CI uses 1.25.

# Tasks: idle log heartbeat

- [x] H1. `pkg/heartbeat` + tests
- [x] H2. Next-run accessors (app, syncback, discovery) + tests
- [x] H3. Wire into `main.go`; document in `docs/SETUP.md`
- [x] H4. Verify: gofmt, vet, tests, race, live run

## Configurable log heartbeat (Dec 2026)

- [x] Env var, tests, docs

# Tasks: boundary audit, second pass (see plan.md)

- [x] S1 to S39 with tests; mutation checks on the central ones
- [x] `ci.yml`: gofmt, vet, race tests, govulncheck (PR, master, weekly); PR trigger moved out of `docker-publish.yml`
- [x] Docs: CONFIGURATION.md, docs/SETUP.md

### Not verifiable here

- [ ] Live Google and Immich: `GP2IMMICH_INTEGRATION=1 go test ./pkg/googlephotos -run Integration`, then one sync on pihole1.
- [ ] S19 relies on the usual batchexecute error format (status at index 5); check with a refused album add.

# Tasks: boundary audit, third pass (see plan.md)

- [x] U1 to U18 with tests, each reproduced on v1.1.1 first
- [x] Docs: CONFIGURATION.md

### Not verifiable here

- [ ] Live Google and Immich: one sync on pihole1; rename an album in Immich and check that no second one appears.
- [ ] U4 relies on Google answering a refused add with status 3, 5, 6, 7 or 9.

# Tasks: Immich API by version (see plan.md)

- [x] Version detection, both APIs, fallback by answer; tests for 2.7 to 5.0, also with an unknown or wrong version
- [x] Log version and API, note below version 4
- [x] V1 to V4 with tests
- [x] Docs: CONFIGURATION.md

### Not verifiable here

- [ ] Live Immich 4: one sync on pihole1; check the "Immich version" log line.
- [ ] Immich 5 isn't released; its behavior is taken from the deprecations in 4.0.

# Tasks: fourth audit (see plan.md)

- [x] W1 to W7 with tests
- [x] Docs: CHANGELOG.md, CONFIGURATION.md, comparison in docs/SETUP.md

### Not verifiable here

- [ ] W2: import a new evening video and check its day in Immich.
- [ ] W4: upload one Pixel motion photo and check that Google shows a single item.

# Tasks: v1.2.0 (see plan.md)

- [x] `repairTimes`, `reuseExistingFiles` and X1 with tests; settings in the Web UI
- [x] Docs: CHANGELOG.md, CONFIGURATION.md, comparison in docs/SETUP.md

### Not verifiable here

- [ ] `repairTimes`: note one evening video that shows the next day, turn it on, sync, check the video.
- [ ] `reuseExistingFiles`: one photo from the phone that is also in a synced album; then the same with an edited photo.

# Tasks: v1.2.2

- [x] Docs against code: `dataDir`, `/api/test-connection`; made-up names in the examples

# Tasks: v1.2.3

- [x] Quadlet: comments behind values broke the start
- [ ] Tag v1.2.3 after merge (owner); v1.2.2 was never tagged

# Tasks: v1.3.0 (see plan.md)

- [x] `onSessionExpired` for Immich and ntfy, with tests
- [x] Preview: `/api/preview`, button per album, panel for a new link, with tests
- [x] Weekly workflow that watches the original
- [x] Docs: CHANGELOG.md, CONFIGURATION.md, comparison in docs/SETUP.md

### Not verifiable here

- [ ] Preview of a real shared album and of a real private album.
- [ ] Session alert with cookies that Google really refuses.
