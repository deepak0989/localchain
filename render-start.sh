#!/bin/sh
set -eu

DATA_DIR="${DATA_DIR:-/var/data}"
PORT="${PORT:-8080}"

if [ -z "${LOCALCHAIN_ADMIN_TOKEN:-}" ]; then
    echo "LOCALCHAIN_ADMIN_TOKEN must be set for a public Render service" >&2
    exit 1
fi

case "$PORT" in
    ''|*[!0-9]*)
        echo "PORT must be numeric" >&2
        exit 1
        ;;
esac

mkdir -p "$DATA_DIR"
if [ ! -f "$DATA_DIR/state.json" ] && [ ! -f "$DATA_DIR/state.json.bak" ]; then
    ./localchain init --datadir "$DATA_DIR" \
        --alloc "${INITIAL_ALLOCATION:-1000000}" \
        --difficulty "${DIFFICULTY:-1}"
fi

exec ./localchain node --datadir "$DATA_DIR"
