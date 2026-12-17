# syntax=docker/dockerfile:1
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/ZevZev-AI/zevroute/app/gateway.Version=${VERSION}" -o /out/zevroute ./cmd/zevroute \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/zrctl ./cmd/zrctl \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mockupstream ./cmd/mockupstream \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/zrload ./cmd/zrload \
 && mkdir -p /state

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ /usr/local/bin/
# State directory (secret keys, LKG) owned by nonroot, so volumes mounted here are writable.
COPY --from=build --chown=65532:65532 /state /var/lib/zevroute
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/zevroute"]
