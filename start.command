#!/bin/sh
set -eu

CDPATH= cd -- "$(dirname -- "$0")"
exec /bin/sh ./setup.command --start "$@"
