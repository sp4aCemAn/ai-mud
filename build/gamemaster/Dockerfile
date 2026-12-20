# syntax=docker/dockerfile:1.4
# Pinned by digest (multi-arch index); keep compose/CI digests aligned (WP-24).
FROM --platform=$BUILDPLATFORM golang:1.25-alpine@sha256:1ae0735f00daffa3aaf1363a5184c0d2dc55c78e3db4ec70241cdac97bf84b59 AS builder

WORKDIR /src
ENV CGO_ENABLED 0
ENV GOPATH /go
ENV GOCACHE /go-build

# Only the build inputs are copied (the repo root .dockerignore keeps .env,
# .ssh, tests, transcripts, and build artifacts out of the build context).
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod/cache \
    go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY configs ./configs

RUN --mount=type=cache,target=/go-build \
    go build -o /bin/server ./cmd/app/server

# stage 2: runtime with CA certs and a non-root user

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

RUN apk add --no-cache ca-certificates \
    && addgroup -S -g 10001 aimud \
    && adduser -S -D -H -u 10001 -G aimud aimud \
    && install -d -m 0700 -o aimud -g aimud /.ssh

COPY --from=builder /bin/server /server
# default configs live at /configs (relative `configs/...` from WORKDIR /);
# compose mounts ../configs:/configs:ro over this same path
COPY --from=builder /src/configs /configs

EXPOSE 2525 8081

USER 10001:10001
WORKDIR /
CMD ["/server"]
