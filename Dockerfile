# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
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

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
RUN apk --no-cache add ca-certificates curl
WORKDIR /app
COPY --link --from=builder /bin/flowdav /usr/local/bin/flowdav
COPY --link configs/flowdav.json.example /app/
RUN mkdir -p /app/configs && chown 1000:1000 /app/configs
USER 1000
CMD ["flowdav", "--help"]
