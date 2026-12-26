#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
export CGO_ENABLED=0
action=${1:-all}
case "$action" in
    all|check) go vet ./... ;;
    test|build) ;;
    *) echo "usage: sh scripts/build.sh [check|test|build|all]" >&2; exit 2 ;;
esac
case "$action" in all|check|test) go test -count=1 ./... ;; esac
case "$action" in all|build) go build -trimpath -buildvcs=false -o wecom-agent-dock ./cmd/wecom-agent-dock ;; esac
