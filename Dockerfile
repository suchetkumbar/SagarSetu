# syntax=docker/dockerfile:1.12
# One Dockerfile builds every Go binary; CMD selects which (e.g. services/api).
# Cross-compiles on the build platform, so a linux/amd64 + linux/arm64 build
# needs no QEMU emulation for the Go compile step.
ARG GO_VERSION=1.27.4

# Base images are pinned by multi-arch index digest (Renovate updates both
# the tag and the digest together).
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
ARG CMD=services/api
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY pkg ./pkg
COPY services ./services
COPY tools ./tools
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags="-s -w -X sagarsetu/pkg/buildinfo.Version=${VERSION} -X sagarsetu/pkg/buildinfo.Commit=${COMMIT}" \
      -o /out/app ./${CMD}

# distroless/static: no shell, no package manager, runs as UID 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
