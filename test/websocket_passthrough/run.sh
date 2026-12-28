#!/bin/sh
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# A real WebSocket server behind the gateway: server.py, written with the
# websockets package, which the gateway starts and relays to. check.py talks
# to it directly and through the gateway and compares.
#
#   PYTHON=/path/to/python sh test/websocket_passthrough/run.sh
#
# Needs Go, and a Python with the websockets package (PYTHON names it).
set -eu

PYTHON=${PYTHON:-python3}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
gateway=

cleanup() {
    [ -z "$gateway" ] || kill "$gateway" 2>/dev/null || true
    [ -z "$gateway" ] || wait "$gateway" 2>/dev/null || true
    rm -rf "$work"
}
trap cleanup EXIT

(cd "$root" && CGO_ENABLED=0 go build -o "$work/dhgateway" ./cmd/dhgateway)
sed -e "s|\"python3\"|\"$PYTHON\"|" "$here/dh-gateway.yaml" >"$work/dh-gateway.yaml"
# the server is started from this directory; exec, for the gateway to be the
# process that is stopped at the end
(cd "$here" && exec "$work/dhgateway" run --config "$work/dh-gateway.yaml" >"$work/gateway.log" 2>&1) &
gateway=$!

tries=0
until [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 http://127.0.0.1:19082/ready || true)" = "200" ]; do
    tries=$((tries + 1))
    if [ "$tries" -ge 100 ]; then
        echo "FAILED: the gateway is not ready" >&2
        tail -20 "$work/gateway.log" >&2
        exit 1
    fi
    sleep 0.2
done

if ! "$PYTHON" "$here/check.py" 19090 19001 19082; then
    echo "--- gateway log" >&2
    tail -20 "$work/gateway.log" >&2
    exit 1
fi
echo "== done =="
