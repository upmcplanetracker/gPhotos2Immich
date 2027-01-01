# syntax=docker/dockerfile:1
#
# Hardened amd64 image:
#   - base images pinned to a digest (kept current by Dependabot)
#   - static, stripped, reproducible Go binary owned by root and read-only
#   - runs as UID/GID 1000 with no root entrypoint and no su-exec
#   - works with a read-only root filesystem: only /app/data and the bind-mounted
#     /app/config.json need to be writable
#   - built-in health check through `gphotos2immich healthcheck`

FROM golang:1.27-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/gphotos2immich .

# The optional Immich -> Google Photos uploader, built from the pinned upstream
# tag with a current Go toolchain. The prebuilt release binary embeds an older
# Go standard library with HIGH findings that upstream has not yet rebuilt.
# Same flags as upstream's Linux CLI release build.
FROM golang:1.27-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS gotohp

# When changing this, compare supportedFormats in its core/upload.go with pkg/gphotos/formats.go.
ARG GOTOHP_VERSION=v0.11.1
ARG GOTOHP_COMMIT=1ca29b157a286f0910b05c5f41c93c156b3340f3

# Tags can move, so the checkout is verified against the commit it must be.
RUN apk add --no-cache git \
    && git clone --quiet --depth 1 --branch "${GOTOHP_VERSION}" https://github.com/xob0t/gotohp /src \
    && test "$(git -C /src rev-parse HEAD)" = "${GOTOHP_COMMIT}"
WORKDIR /src
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -tags cli -trimpath -buildvcs=false -ldflags="-w -s" -o /gotohp-cli .

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

LABEL org.opencontainers.image.title="gPhotos2Immich" \
      org.opencontainers.image.description="Google Photos album sync for Immich (hardened fork)" \
      org.opencontainers.image.source="https://github.com/upmcplanetracker/gPhotos2Immich" \
      org.opencontainers.image.licenses="AGPL-3.0-only"

# apk upgrade first: pulls the fixed busybox (CVE-2026-124747) ahead of the base image's rebuild.
RUN apk upgrade --no-cache \
    && apk add --no-cache ca-certificates tzdata \
    && addgroup -g 1000 app \
    && adduser -u 1000 -G app -D -H -h /app/data -s /sbin/nologin app \
    && mkdir -p /app/data \
    && chown app:app /app/data \
    && chmod 0750 /app/data

WORKDIR /app

COPY --from=builder --chmod=0755 /out/gphotos2immich /usr/local/bin/gphotos2immich
COPY --from=gotohp --chmod=0755 /gotohp-cli /app/gotohp-cli
# Both licenses require their text to ship with every copy.
COPY --chmod=0644 LICENSE /usr/share/licenses/gphotos2immich/LICENSE
COPY --from=gotohp --chmod=0644 /src/LICENSE /usr/share/licenses/gotohp/LICENSE

# gotohp-cli keeps small local caches relative to HOME.
ENV HOME=/app/data \
    PORT=8080

USER 1000:1000
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=6s --start-period=30s --retries=3 \
    CMD ["gphotos2immich", "healthcheck"]

ENTRYPOINT ["gphotos2immich"]
