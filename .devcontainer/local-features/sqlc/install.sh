#!/usr/bin/env bash
set -eux

if ! command -v go >/dev/null 2>&1; then
    export PATH="/usr/local/go/bin:${PATH}"
fi

GOPATH=/tmp/sqlc-gopath \
    GOBIN=/usr/local/bin \
    GOCACHE=/tmp/sqlc-gocache \
    GOMODCACHE=/tmp/sqlc-modcache \
    go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.28.0
rm -rf /tmp/sqlc-gopath /tmp/sqlc-gocache /tmp/sqlc-modcache
sqlc version
