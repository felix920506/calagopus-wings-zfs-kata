#!/bin/sh
# Build a static calagopus-docker-proxy binary with the official Go image
# (no Go toolchain needed on the host). Runs the tests first.
set -eu
cd "$(dirname "$0")"
docker run --rm --runtime runc -u "$(id -u):$(id -g)" -e HOME=/tmp -e CGO_ENABLED=0 \
  -v "$PWD":/src -w /src golang:1.25 sh -c '
    test -z "$(gofmt -l .)" || { gofmt -l .; exit 1; }
    go vet ./... && go test ./... && go build -trimpath -ldflags=-s -o calagopus-docker-proxy .'
ls -l calagopus-docker-proxy
