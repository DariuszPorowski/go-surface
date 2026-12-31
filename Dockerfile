# The gsfc release binary with the Go toolchain that analysis runs.
# GoReleaser builds this image (dockers_v2 in .goreleaser.yml) from the same
# binaries it puts in the Linux archives. The image runs no build steps, so
# every platform builds without emulation.
FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50

ARG TARGETPLATFORM
COPY --chmod=755 ${TARGETPLATFORM}/gsfc /usr/local/bin/gsfc
COPY LICENSE dist/THIRD_PARTY_NOTICES.txt /usr/local/share/doc/go-surface/

# Go keeps its build cache and settings under HOME. The base image makes
# GOPATH (/go), which holds the module cache, writable by every user, and a
# new volume mounted there keeps those permissions.
ENV HOME=/tmp
USER 65532:65532
WORKDIR /src
ENTRYPOINT ["/usr/local/bin/gsfc"]
