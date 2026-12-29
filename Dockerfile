# syntax=docker/dockerfile:1
# Copyright 2026 JC-Lab
# SPDX-License-Identifier: EPL-2.0

# Multi-target build for DuruPages components.
#   docker build --target controller -t durupages/controller .
#   docker build --target router     -t durupages/router .
#   docker build --target hub        -t durupages/hub .
#   docker build --target worker     -t durupages/worker .   # shim + workerd

# Where the worker image takes workerd from: workerd-fetch is the official release,
# workerd-native our build of it (native/durupages-workerd), which published
# images use.
ARG WORKERD_SOURCE=workerd-fetch

FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /out/ ./cmd/...

# The official workerd release. This is the only place that names the version; the
# e2e stack, CI and native/durupages-workerd follow it.
FROM --platform=$BUILDPLATFORM debian:trixie-slim AS workerd-fetch
ARG TARGETARCH
ARG WORKERD_VERSION=1.20261225.1
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) pkg=workerd-linux-64 ;; \
      arm64) pkg=workerd-linux-arm64 ;; \
      *) echo "no workerd release for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://registry.npmjs.org/@cloudflare/$pkg/-/$pkg-$WORKERD_VERSION.tgz" -o /tmp/workerd.tgz; \
    tar -xzf /tmp/workerd.tgz -C /tmp; \
    install -m 0755 /tmp/package/bin/workerd /usr/local/bin/workerd

FROM scratch AS workerd-native
ARG TARGETARCH
COPY native/durupages-workerd/bin/workerd-$TARGETARCH /usr/local/bin/workerd

FROM $WORKERD_SOURCE AS workerd

FROM gcr.io/distroless/static-debian12:nonroot AS controller
COPY --from=build /out/durupages-controller /durupages-controller
ENTRYPOINT ["/durupages-controller"]

FROM gcr.io/distroless/static-debian12:nonroot AS router
COPY --from=build /out/durupages-router /durupages-router
ENTRYPOINT ["/durupages-router"]

FROM gcr.io/distroless/static-debian12:nonroot AS hub
COPY --from=build /out/durupages-hub /durupages-hub
ENTRYPOINT ["/durupages-hub"]

# The worker image needs a libc for workerd; use debian-slim (still nonroot).
FROM debian:trixie-slim AS worker
RUN useradd -u 10001 -r shim && useradd -u 10002 -r workerd
# workerd does not start without CA certificates, and pages need them for HTTPS.
COPY --from=workerd-fetch /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=workerd /usr/local/bin/workerd /usr/local/bin/workerd
COPY --from=build /out/durupages-worker-shim /durupages-worker-shim
USER 10001
ENV DURUPAGES_WORKERD_BIN=/usr/local/bin/workerd
ENTRYPOINT ["/durupages-worker-shim"]
