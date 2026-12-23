#!/bin/sh
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Runs the gateway as a sidecar (topology T2): the workload in one container,
# the gateway in another, sharing a network namespace as the containers of a
# pod do. A third container holds the namespace, as the pause container of a
# pod does, so that the workload can restart without taking it away.
#
# It checks that the gateway waits for the workload, relays to it, reports
# not ready while the workload container restarts, and recovers. Then the
# same over a Unix socket on a shared volume.
#
#   sh test/sidecar/run.sh
#
# Needs Go and a container engine (docker, or podman behind the docker
# command). DOCKER names the command; GOARCH the architecture of the images.
set -eu

DOCKER=${DOCKER:-docker}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
suffix=$$
pause=dh-sidecar-pause-$suffix
engine=dh-sidecar-engine-$suffix
gateway=dh-sidecar-gateway-$suffix
volume=dh-sidecar-shared-$suffix
api=${API_PORT:-18080}
health=${HEALTH_PORT:-18082}

cleanup() {
    # the container that holds the namespace goes last: the others depend on it
    $DOCKER rm -f "$gateway" >/dev/null 2>&1 || true
    $DOCKER rm -f "$engine" >/dev/null 2>&1 || true
    $DOCKER rm -f "$pause" >/dev/null 2>&1 || true
    $DOCKER volume rm "$volume" >/dev/null 2>&1 || true
    $DOCKER rmi dh-sidecar/gateway:test dh-sidecar/engine:test >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT

fail() {
    echo "FAILED: $1" >&2
    echo "--- gateway log" >&2
    $DOCKER logs --tail 30 "$gateway" >&2 2>&1 || true
    exit 1
}

# status <url>: the HTTP status of a GET, 000 when nothing answers
status() {
    curl -s -o /dev/null -w '%{http_code}' --max-time 3 "$1" || true
}

# wait_status <url> <status> <what>: until the URL answers with the status
wait_status() {
    tries=0
    while [ "$(status "$1")" != "$2" ]; do
        tries=$((tries + 1))
        [ $tries -lt 150 ] || fail "$3 (the last status of $1 was $(status "$1"), expected $2)"
        sleep 0.2
    done
}

chat() {
    curl -s --max-time 10 -H 'Content-Type: application/json' -w '\n%{http_code}' \
        -d '{"model": "my-model", "messages": [{"role": "user", "content": "one two"}], "max_tokens": 3}' \
        "http://127.0.0.1:$api/v1/chat/completions"
}

echo "== build =="
arch=${GOARCH:-$(go env GOARCH)}
(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/dhgateway" ./cmd/dhgateway)
(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/mock" ./test/openai/mock)
cp "$here/Dockerfile" "$work/"
$DOCKER build -q --platform "linux/$arch" --target gateway -t dh-sidecar/gateway:test "$work" >/dev/null
$DOCKER build -q --platform "linux/$arch" --target engine -t dh-sidecar/engine:test "$work" >/dev/null

echo "== a pod: the gateway first, then the engine =="
# The namespace of the pod, with the ports the pod exposes: not the engine's.
# Any image that stays up holds it; in a pod it is the pause container.
$DOCKER run -d --name "$pause" -p "127.0.0.1:$api:8080" -p "127.0.0.1:$health:8082" \
    "${PAUSE_IMAGE:-debian:stable-slim}" sleep infinity >/dev/null

$DOCKER run -d --name "$gateway" --network "container:$pause" \
    -v "$here/dh-gateway.yaml:/etc/dh/dh-gateway.yaml:ro" dh-sidecar/gateway:test >/dev/null
# the gateway is up and waits: live, started not yet, not ready
wait_status "http://127.0.0.1:$health/live" 200 "the gateway does not answer its health endpoint"
[ "$(status "http://127.0.0.1:$health/ready")" = 503 ] || fail "the gateway is ready without an engine"
[ "$(status "http://127.0.0.1:$health/startup")" = 503 ] || fail "the gateway reports started without an engine"
curl -s "http://127.0.0.1:$health/ready" | grep -q 'workload.started' || fail "the health endpoint does not name its gates"
[ "$(status "http://127.0.0.1:$api/v1/models")" = 000 ] || fail "the interface is open before the engine is ready"

$DOCKER run -d --name "$engine" --network "container:$pause" dh-sidecar/engine:test \
    -address 127.0.0.1:8001 -models my-model >/dev/null
wait_status "http://127.0.0.1:$health/ready" 200 "the gateway did not become ready with the engine"
answer=$(chat)
echo "$answer" | grep -q '"content":"t0 t1 t2"' || fail "unexpected answer: $answer"
echo "ready, and a chat is answered through the gateway"

echo "== the engine is not reachable from outside the pod =="
# only the ports of the gateway are published; the engine listens on loopback
[ "$(status "http://127.0.0.1:8001/health")" != 200 ] || echo "(something else answers on port 8001 of this machine: not checked)"

echo "== the engine container restarts =="
$DOCKER stop -t 1 "$engine" >/dev/null
wait_status "http://127.0.0.1:$health/ready" 503 "the gateway stayed ready without its engine"
[ "$(status "http://127.0.0.1:$health/live")" = 200 ] || fail "the gateway is not live while the engine restarts: it would be restarted too"
answer=$(chat)
echo "$answer" | grep -q '"code":"gateway_upstream"' || fail "a call without an engine: $answer"
[ "$(echo "$answer" | tail -1)" = 502 ] || fail "a call without an engine was answered with $(echo "$answer" | tail -1)"
$DOCKER start "$engine" >/dev/null
wait_status "http://127.0.0.1:$health/ready" 200 "the gateway did not recover when the engine came back"
chat | grep -q '"content":"t0 t1 t2"' || fail "no answer after the engine came back"
echo "not ready while it was away, 502 from the gateway meanwhile, ready again after"

echo "== the pod stops =="
$DOCKER stop -t 10 "$gateway" >/dev/null
code=$($DOCKER inspect -f '{{.State.ExitCode}}' "$gateway")
[ "$code" = 0 ] || fail "the gateway exited with $code on SIGTERM"
$DOCKER rm -f "$gateway" "$engine" >/dev/null

echo "== the same over a Unix socket on a shared volume =="
$DOCKER volume create "$volume" >/dev/null
# no network for the engine at all: the socket is its only door
$DOCKER run -d --name "$engine" --network none -v "$volume:/shared" dh-sidecar/engine:test \
    -address unix:///shared/engine.sock -models my-model >/dev/null
$DOCKER run -d --name "$gateway" --network "container:$pause" -v "$volume:/shared" \
    -v "$here/dh-gateway-socket.yaml:/etc/dh/dh-gateway.yaml:ro" dh-sidecar/gateway:test >/dev/null
wait_status "http://127.0.0.1:$health/ready" 200 "the gateway did not become ready over the socket"
chat | grep -q '"content":"t0 t1 t2"' || fail "no answer over the socket"
echo "a chat is answered over the socket"

echo "== done =="
