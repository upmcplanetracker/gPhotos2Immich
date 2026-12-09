# syntax=docker/dockerfile:1
#
# Hardened amd64 image:
#   - pinned base images (kept current by Dependabot)
#   - static, stripped, reproducible Go binary owned by root and read-only
#   - runs as UID/GID 1000 with no root entrypoint and no su-exec
#   - works with a read-only root filesystem: only /app/data and the bind-mounted
#     /app/config.json need to be writable
#   - built-in health check through `gphotos2immich healthcheck`

FROM golang:1.26-alpine3.22 AS builder

WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/gphotos2immich .

# The optional Immich -> Google Photos uploader. Pinned and checksum-verified.
FROM alpine:3.25 AS gotohp

ARG GOTOHP_VERSION=v0.11.0
ARG GOTOHP_SHA256=945021d5dbc36a96f53121eb4f907ace39d9457cea1b43107ed1986441b29030

RUN apk add --no-cache wget \
    && wget -q -O /gotohp-cli "https://github.com/xob0t/gotohp/releases/download/${GOTOHP_VERSION}/gotohp-cli_amd64" \
    && echo "${GOTOHP_SHA256}  /gotohp-cli" | sha256sum -c -

FROM alpine:3.25

LABEL org.opencontainers.image.title="gPhotos2Immich" \
      org.opencontainers.image.description="Google Photos album sync for Immich (hardened fork)" \
      org.opencontainers.image.source="https://github.com/upmcplanetracker/gPhotos2Immich" \
      org.opencontainers.image.licenses="AGPL-3.0-only"

RUN apk --no-cache add ca-certificates tzdata \
    && addgroup -g 1000 app \
    && adduser -u 1000 -G app -D -H -h /app/data -s /sbin/nologin app \
    && mkdir -p /app/data \
    && chown app:app /app/data \
    && chmod 0750 /app/data

WORKDIR /app

COPY --from=builder --chmod=0755 /out/gphotos2immich /usr/local/bin/gphotos2immich
COPY --from=gotohp --chmod=0755 /gotohp-cli /app/gotohp-cli

# gotohp-cli keeps small local caches relative to HOME.
ENV HOME=/app/data \
    PORT=8080

USER 1000:1000
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=6s --start-period=30s --retries=3 \
    CMD ["gphotos2immich", "healthcheck"]

ENTRYPOINT ["gphotos2immich"]
