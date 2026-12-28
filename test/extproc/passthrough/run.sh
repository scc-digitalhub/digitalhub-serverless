#!/bin/sh
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# An external processor that is a server already, behind the gateway, with a
# real Envoy in front:
#
#   client -> Envoy -> upstream service (an echo)
#               |
#               +-- ext_proc --> gateway (extproc, relays) --> the processor
#
# The processor is the function of ../test_handler.py, served by a second
# gateway: for the first one it is just a process that speaks ext_proc over
# gRPC. The same requests go through Envoy with the processor reached
# directly and with the relaying gateway in between, and what the client
# gets is compared.
#
#   DH_PYTHON=/path/to/python sh test/extproc/passthrough/run.sh
#
# Needs Go, Python 3 and a container engine for Envoy (docker, or podman
# behind the docker command). DOCKER names the command.
set -eu

DOCKER=${DOCKER:-docker}
PYTHON=${DH_PYTHON:-python3}
ENVOY_IMAGE=${ENVOY_IMAGE:-envoyproxy/envoy:v1.31-latest}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
work=$(mktemp -d)
envoy=dh-extproc-envoy-$$
processor_port=${PROCESSOR_PORT:-15051}
relay_port=${RELAY_PORT:-15052}
echo_port=${ECHO_PORT:-18000}
envoy_port=${ENVOY_PORT:-18080}
health_port=${HEALTH_PORT:-18082}
pids=

cleanup() {
    $DOCKER rm -f "$envoy" >/dev/null 2>&1 || true
    for pid in $pids; do
        kill "$pid" 2>/dev/null || true
    done
    for pid in $pids; do
        wait "$pid" 2>/dev/null || true
    done
    rm -rf "$work"
}
trap cleanup EXIT

fail() {
    echo "FAILED: $1" >&2
    for log in "$work"/*.log; do
        echo "--- $log" >&2
        tail -20 "$log" >&2 || true
    done
    $DOCKER logs --tail 20 "$envoy" >&2 2>&1 || true
    exit 1
}

# wait_for <url> <what>: until the URL answers 200
wait_for() {
    tries=0
    until [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "$1" || true)" = "200" ]; do
        tries=$((tries + 1))
        [ "$tries" -lt 150 ] || fail "$2"
        sleep 0.2
    done
}

echo "== building =="
(cd "$root" && CGO_ENABLED=0 go build -o "$work/dhgateway" ./cmd/dhgateway)
(cd "$root/test/extproc/envoy-compose/_mocks/echo" && go build -o "$work/echo" .)

# the upstream service of Envoy
"$work/echo" -port "$echo_port" >"$work/echo.log" 2>&1 &
pids="$pids $!"

# the processor: the function of this scenario, under a gateway of its own
cat >"$work/processor.yaml" <<YAML
version: 1
workload: {kind: python, handler: "test_handler:handler_serve", workers: 2}
interfaces:
  - kind: extproc
    type: wrapprocessor
    port: $processor_port
    processingOptions: {requestIdHeaderName: x-request-id, bufferStreamedBodies: true, perRequestBodyBufferBytes: 102400, decompressBodies: true}
health: {address: "127.0.0.1:$((health_port + 1))"}
YAML
DH_PYTHON=$PYTHON PYTHONPATH="$root/test/extproc:$root/py" "$work/dhgateway" run --config "$work/processor.yaml" >"$work/processor.log" 2>&1 &
pids="$pids $!"

# the gateway under test: in front of that processor, which it did not start
cat >"$work/relay.yaml" <<YAML
version: 1
workload: {kind: server, grpc: "127.0.0.1:$processor_port"}
interfaces:
  - {kind: extproc, name: filter, port: $relay_port}
health: {address: "127.0.0.1:$health_port"}
metrics: {prometheus: true}
YAML
"$work/dhgateway" validate --config "$work/relay.yaml" || fail "the configuration of the relaying gateway is not valid"
"$work/dhgateway" run --config "$work/relay.yaml" >"$work/relay.log" 2>&1 &
pids="$pids $!"
wait_for "http://127.0.0.1:$((health_port + 1))/ready" "the processor is not ready"
wait_for "http://127.0.0.1:$health_port/ready" "the relaying gateway is not ready"

# envoy_config <port of the ext_proc cluster>
envoy_config() {
    sed -e "s/EXTPROC_PORT/$1/" -e "s/UPSTREAM_PORT/$echo_port/" "$here/envoy.yaml" >"$work/envoy.yaml"
}

# stable: an answer of the echo without what changes from one request to the next
stable() {
    sed -e 's/"Datetime":"[^"]*"//' -e 's/"X-Request-Id":\[[^]]*\]//'
}

# through_envoy <port of the ext_proc cluster> <file for the answers>
through_envoy() {
    envoy_config "$1"
    $DOCKER rm -f "$envoy" >/dev/null 2>&1 || true
    $DOCKER run -d --name "$envoy" -p "$envoy_port:8000" -v "$work/envoy.yaml:/etc/envoy/envoy.yaml:ro" \
        --entrypoint /usr/local/bin/envoy "$ENVOY_IMAGE" --config-path /etc/envoy/envoy.yaml --log-level error >/dev/null
    tries=0
    until curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$envoy_port/no-extproc/ready"; do
        tries=$((tries + 1))
        [ "$tries" -lt 100 ] || fail "Envoy does not answer"
        sleep 0.2
    done
    : >"$2"
    # a body the processor changes on its way in and on its way back
    # (the echo writes the time and the id of each request: they are taken out)
    curl -s --max-time 10 -X POST -d 'a request body' "http://127.0.0.1:$envoy_port/items" | stable >>"$2"
    echo >>"$2"
    # a larger one, and several at the same time
    head -c 60000 /dev/zero | tr '\0' 'x' >"$work/large"
    curl -s --max-time 10 -X POST --data-binary "@$work/large" "http://127.0.0.1:$envoy_port/large" | stable | wc -c | tr -d ' ' >>"$2"
    for index in 1 2 3 4 5 6 7 8; do
        curl -s -o /dev/null -w '%{http_code}\n' --max-time 10 -X POST -d "body $index" "http://127.0.0.1:$envoy_port/n/$index" >>"$work/codes.$1" &
    done
    wait_codes=0
    until [ "$(wc -l <"$work/codes.$1" 2>/dev/null | tr -d ' ')" = "8" ]; do
        wait_codes=$((wait_codes + 1))
        [ "$wait_codes" -lt 100 ] || fail "the concurrent requests did not all end"
        sleep 0.2
    done
    sort -u "$work/codes.$1" >>"$2"
    # a route that the processor is not asked about
    curl -s --max-time 10 -X POST -d 'untouched' "http://127.0.0.1:$envoy_port/no-extproc/x" | grep -o '"Body":"[^"]*"' >>"$2"
}

echo "== Envoy with the processor reached directly =="
through_envoy "$processor_port" "$work/direct.txt"
echo "== Envoy with the gateway in front of the processor =="
through_envoy "$relay_port" "$work/relayed.txt"

grep -q 'a request body - preprocessed' "$work/relayed.txt" || fail "the request body was not processed: $(cat "$work/relayed.txt")"
grep -q -- '- postprocessed' "$work/relayed.txt" || fail "the response body was not processed: $(cat "$work/relayed.txt")"
if ! diff "$work/direct.txt" "$work/relayed.txt" >"$work/diff.txt"; then
    cat "$work/diff.txt" >&2
    fail "the client sees something else with the gateway in between"
fi
echo "the client gets the same, with the request and the response processed"

# what the gateway knows of the streams it relayed
metrics=$(curl -s "http://127.0.0.1:$health_port/metrics")
echo "$metrics" | grep 'dh_extproc_messages_total{' | grep 'direction="received"' | grep -q 'dh_extproc_phase="request_body"' || fail "no count of the messages by phase: $(echo "$metrics" | grep dh_extproc || true)"
echo "$metrics" | grep 'dh_extproc_messages_total{' | sed -e 's/,otel_scope[^}]*//' -e 's/^/    /'
echo "the messages of the streams are counted by phase"

# the processor goes away: the gateway says so, and Envoy fails the request
kill $(echo $pids | awk '{print $2}') 2>/dev/null || true
tries=0
until [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "http://127.0.0.1:$health_port/ready" || true)" = "503" ]; do
    tries=$((tries + 1))
    [ "$tries" -lt 100 ] || fail "the gateway is still ready without its processor"
    sleep 0.2
done
code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 -X POST -d 'x' "http://127.0.0.1:$envoy_port/items" || true)
[ "$code" = "500" ] || [ "$code" = "503" ] || [ "$code" = "504" ] || fail "a request without the processor was answered $code"
echo "not ready without the processor, and Envoy answers $code meanwhile"
echo "== done =="
