#!/bin/sh
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# A real model server of the Open Inference protocol behind the gateway:
# MLServer with a model that gives its inputs back. The gateway starts it and
# relays REST and gRPC to it; the same requests are sent to MLServer directly
# and through the gateway, and compared.
#
#   MLSERVER=/path/to/venv/bin/mlserver sh test/openinference/mlserver/run.sh
#
# MLSERVER is the mlserver command of an environment that has it
# (pip install mlserver). PYTHON runs the check: it needs the packages of
# test/openinference/integration/requirements.txt.
set -eu

MLSERVER=${MLSERVER:-mlserver}
PYTHON=${PYTHON:-python3}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
work=$(mktemp -d)
gateway=

cleanup() {
    [ -z "$gateway" ] || kill "$gateway" 2>/dev/null || true
    [ -z "$gateway" ] || wait "$gateway" 2>/dev/null || true
    rm -rf "$work"
}
trap cleanup EXIT

(cd "$root" && CGO_ENABLED=0 go build -o "$work/dhgateway" ./cmd/dhgateway)
sed -e "s|MLSERVER|$MLSERVER|" -e "s|MODEL_DIR|$here/model|" "$here/dh-gateway.yaml" > "$work/dh-gateway.yaml"

# the model is a module next to its settings
(cd "$here/model" && exec "$work/dhgateway" run --config "$work/dh-gateway.yaml") > "$work/gateway.log" 2>&1 &
gateway=$!

tries=0
until [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 http://127.0.0.1:18182/ready || true)" = 200 ]; do
    tries=$((tries + 1))
    if [ $tries -gt 120 ] || ! kill -0 "$gateway" 2>/dev/null; then
        echo "the gateway is not ready" >&2
        tail -30 "$work/gateway.log" >&2
        exit 1
    fi
    sleep 1
done
echo "ready: $(curl -s http://127.0.0.1:18182/ready | tr -d '\n' | cut -c1-200)"

"$PYTHON" "$here/check.py"
"$PYTHON" "$here/check_triton.py"

kill -TERM "$gateway"
code=0
wait "$gateway" || code=$?
gateway=
[ "$code" = 0 ] || { echo "the gateway exited with $code" >&2; tail -20 "$work/gateway.log" >&2; exit 1; }
! curl -s -o /dev/null --max-time 2 http://127.0.0.1:18185/v2/health/live || { echo "MLServer is still running" >&2; exit 1; }
echo "== done =="
