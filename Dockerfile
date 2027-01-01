# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS builder
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /app
COPY --link go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY --link . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /bin/flowdav ./cmd/flowdav

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk --no-cache add ca-certificates curl
WORKDIR /app
COPY --link --from=builder /bin/flowdav /usr/local/bin/flowdav
COPY --link configs/flowdav.json.example /app/
RUN mkdir -p /app/configs && chown 1000:1000 /app/configs
USER 1000
CMD ["flowdav", "--help"]
