# Container image for csi-hostupplugin.
#
# The node plugin shells out to blkid, mkfs.ext4/mkfs.xfs, mount and umount
# (pkg/driver/mounter), so the runtime image must carry util-linux, e2fsprogs
# and xfsprogs — a bare distroless image would not work.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${VERSION}" \
    -o /csi-hostupplugin ./cmd/csi-hostupplugin

FROM alpine:3.21
RUN apk add --no-cache ca-certificates util-linux e2fsprogs xfsprogs
COPY --from=build /csi-hostupplugin /usr/bin/csi-hostupplugin
ENTRYPOINT ["/usr/bin/csi-hostupplugin"]