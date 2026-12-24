# syntax=docker/dockerfile:1

# Multi-stage build producing a minimal, non-root controller image.
#
# Base images are pinned by digest and reviewed against Dependabot updates.
# The runtime is distroless/static:nonroot: no shell, no package manager,
# no compiler, trusted CA certificates included.

ARG GO_BUILDER=golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
ARG RUNTIME_BASE=gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

FROM --platform=$BUILDPLATFORM ${GO_BUILDER} AS build

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
# TARGETARCH is provided by buildx for multi-platform builds. Declaring it
# here makes the dependency explicit and prevents an empty GOARCH (which
# would silently produce a host-architecture binary) when the argument is
# not supplied.
ARG TARGETARCH

# Prevent unexpected Go toolchain downloads during the release build.
ENV GOTOOLCHAIN=local
WORKDIR /src

# Download dependencies first for layer caching, and verify module integrity.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify

COPY cmd ./cmd
COPY internal ./internal

# Static binary: no libc dependency, runs on distroless/static. TARGETARCH
# is required so a multi-platform build never silently produces a
# host-architecture binary; the build fails loudly if it is empty.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    test -n "${TARGETARCH}" || { echo "TARGETARCH is required for multi-platform builds"; exit 1; } \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags "-s -w \
      -X main.version=${VERSION} \
      -X main.commit=${COMMIT} \
      -X main.date=${DATE} \
      -X github.com/xmrflipflop/github-runner-autoscaler/internal/github.Version=${VERSION} \
      -X github.com/xmrflipflop/github-runner-autoscaler/internal/github.Commit=${COMMIT}" \
    -o /out/github-runner-autoscaler \
    ./cmd/github-runner-autoscaler

FROM ${RUNTIME_BASE}

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

LABEL org.opencontainers.image.title="github-runner-autoscaler" \
      org.opencontainers.image.description="Security-focused autoscaling controller for ephemeral GitHub Actions runners" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${DATE}" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.source="https://github.com/xmrflipflop/github-runner-autoscaler" \
      org.opencontainers.image.vendor="xmrflipflop" \
      io.github-runner-autoscaler.version="${VERSION}"

# distroless/static:nonroot already runs as uid 65532; the Compose example
# additionally enforces user "1000:1000" at deployment time.
COPY --from=build /out/github-runner-autoscaler /github-runner-autoscaler

ENTRYPOINT ["/github-runner-autoscaler"]
CMD ["run"]