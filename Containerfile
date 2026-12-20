# Container image for csi-hostupplugin.
#
# GO_VERSION is resolved from go.mod by the CI workflows; the runtime
# base stays a mutable tag for now (digest pinning deferred, see
# docs/ci.md). The node plugin shells out to blkid, mkfs.ext4/mkfs.xfs,
# mount and umount (pkg/driver/mounter), so the runtime image must carry
# util-linux, e2fsprogs and xfsprogs — a bare distroless image would not
# work.
ARG GO_VERSION=1.27.5
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-X main.version=${VERSION} -w -s" \
    -o /csi-hostupplugin ./cmd/csi-hostupplugin

FROM alpine:3.21
RUN apk add --no-cache ca-certificates util-linux e2fsprogs xfsprogs
COPY --from=build /csi-hostupplugin /usr/bin/csi-hostupplugin
ENTRYPOINT ["/usr/bin/csi-hostupplugin"]