#!/bin/sh
set -eu
if [ "$#" -gt 1 ]; then
    echo 'usage: sh scripts/run.sh [config.yaml]' >&2
    exit 2
fi
cd "$(dirname "$0")/.."
config=${1:-${WECOM_AGENT_DOCK_CONFIG:-config.yaml}}
if [ ! -x ./wecom-agent-dock ]; then
    if [ -f scripts/build.sh ]; then sh scripts/build.sh build
    else echo 'Cannot run ./wecom-agent-dock. Check executable permissions.' >&2; exit 1
    fi
fi
if [ ! -f "$config" ]; then
    ./wecom-agent-dock init-config -out "$config"
    exit 0
fi
exec ./wecom-agent-dock run -config "$config"
