#!/bin/sh
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# A real engine of the OpenAI APIs behind the gateway: llama.cpp's server with
# a small model, in its own image. The gateway is mounted into that image and
# made its command, as the layer volume does in a pod (topology T1). The same
# engine runs a second time without the gateway, and the official client is
# pointed at both.
#
#   sh test/openai/llamacpp/run.sh
#
# It downloads the image of the engine (0.9 GB) and a model (about 100 MB),
# which it keeps in MODEL_CACHE for the next run. Needs Go, a container
# engine, and a Python with the packages of test/openai/requirements.txt
# (PYTHON names it).
set -eu

DOCKER=${DOCKER:-docker}
PYTHON=${PYTHON:-python3}
IMAGE=${IMAGE:-ghcr.io/ggml-org/llama.cpp:server}
MODEL=${MODEL:-bartowski/SmolLM2-135M-Instruct-GGUF:Q4_K_M}
MODEL_CACHE=${MODEL_CACHE:-$HOME/.cache/dh-llamacpp}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
work=$(mktemp -d)
suffix=$$
behind=dh-llamacpp-gateway-$suffix
alone=dh-llamacpp-direct-$suffix
api=${API_PORT:-18090}
health=${HEALTH_PORT:-18092}
direct=${DIRECT_PORT:-18091}

cleanup() {
    $DOCKER rm -f "$behind" "$alone" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT

mkdir -p "$MODEL_CACHE"
arch=$($DOCKER inspect "$IMAGE" --format '{{.Architecture}}' 2>/dev/null || true)
if [ -z "$arch" ]; then
    $DOCKER pull "$IMAGE"
    arch=$($DOCKER inspect "$IMAGE" --format '{{.Architecture}}')
fi
(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/dhgateway" ./cmd/dhgateway)
sed "s|MODEL|$MODEL|" "$here/dh-gateway.yaml" > "$work/dh-gateway.yaml"

echo "== the engine behind the gateway, and the engine alone =="
$DOCKER run -d --name "$behind" -p "127.0.0.1:$api:8080" -p "127.0.0.1:$health:8082" \
    -v "$work/dhgateway:/opt/dh/bin/dhgateway:ro" -v "$work/dh-gateway.yaml:/etc/dh/dh-gateway.yaml:ro" \
    -v "$MODEL_CACHE:/root/.cache" --entrypoint /opt/dh/bin/dhgateway "$IMAGE" run >/dev/null
$DOCKER run -d --name "$alone" -p "127.0.0.1:$direct:8080" -v "$MODEL_CACHE:/root/.cache" \
    "$IMAGE" -hf "$MODEL" --alias smol >/dev/null

# The interface of the gateway opens when the model is loaded and a first
# chat was answered: until then the pod is not ready, and says why.
tries=0
until [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "http://127.0.0.1:$health/ready" || true)" = 200 ]; do
    tries=$((tries + 1))
    # the gateway exits with its engine: a model that cannot be loaded ends here
    if [ $tries -gt 300 ] || [ "$($DOCKER inspect -f '{{.State.Running}}' "$behind")" != true ]; then
        echo "the gateway is not ready; its exit code is $($DOCKER inspect -f '{{.State.ExitCode}}' "$behind")" >&2
        $DOCKER logs --tail 40 "$behind" >&2
        exit 1
    fi
    [ $((tries % 10)) -ne 0 ] || curl -s --max-time 3 "http://127.0.0.1:$health/ready" | tr -d '\n' | cut -c1-300
    [ $((tries % 10)) -ne 0 ] || echo
    sleep 2
done
until [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "http://127.0.0.1:$direct/health" || true)" = 200 ]; do
    [ "$($DOCKER inspect -f '{{.State.Running}}' "$alone")" = true ] || { echo "the engine alone exited" >&2; $DOCKER logs --tail 20 "$alone" >&2; exit 1; }
    sleep 1
done
echo "both are ready"

echo "== the official client against both =="
"$PYTHON" "$here/check.py" "http://127.0.0.1:$direct" "http://127.0.0.1:$api" "http://127.0.0.1:$health"

echo "== the gateway stops the engine =="
$DOCKER stop -t 20 "$behind" >/dev/null
code=$($DOCKER inspect -f '{{.State.ExitCode}}' "$behind")
[ "$code" = 0 ] || { echo "the gateway exited with $code" >&2; $DOCKER logs --tail 20 "$behind" >&2; exit 1; }
echo "== done =="
