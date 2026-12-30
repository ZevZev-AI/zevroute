# syntax=docker/dockerfile:1
# The build stage runs on the build host and cross-compiles, so a multi-arch
# build (docker buildx --platform linux/amd64,linux/arm64) needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN set -e; export CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH; \
    for c in zevroute zrctl mockupstream zrload; do \
      go build -trimpath -ldflags "-s -w -X github.com/ZevZev-AI/zevroute/internal/version.Version=${VERSION}" -o /out/$c ./cmd/$c; \
    done; \
    mkdir -p /state

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ /usr/local/bin/
# State directory (secret keys, LKG) owned by nonroot, so volumes mounted here are writable.
COPY --from=build --chown=65532:65532 /state /var/lib/zevroute
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/zevroute"]
