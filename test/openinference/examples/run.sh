#!/bin/bash

# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Runs one example service in the foreground, for manual testing:
#
#   test/openinference/examples/run.sh tensor_echo|linear_classifier|text_service
#
# PYTHON selects the interpreter running the handler (it needs numpy; see
# ../integration/requirements.txt). Defaults to python3.

set -euo pipefail

EXAMPLES="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPOSITORY="$(cd "$EXAMPLES/../../.." && pwd)"
SERVICE="${1:-}"

if [[ -z "$SERVICE" || ! -f "$EXAMPLES/$SERVICE/dh-gateway.yaml" ]]; then
    echo "usage: $0 <service>, one of:" >&2
    for config in "$EXAMPLES"/*/dh-gateway.yaml; do
        echo "  $(basename "$(dirname "$config")")" >&2
    done
    exit 2
fi

BINARY="$(mktemp -d)/dhgateway"
(cd "$REPOSITORY" && CGO_ENABLED=0 go build -o "$BINARY" ./cmd/dhgateway)

# the function, and the worker package of this repository
export PYTHONPATH="$EXAMPLES/$SERVICE:$REPOSITORY/py"
export DH_PYTHON="${PYTHON:-python3}"

grep -E "model_name|rest_port|grpc_port" "$EXAMPLES/$SERVICE/dh-gateway.yaml" | sed 's/^ */  /'
exec "$BINARY" run --config "$EXAMPLES/$SERVICE/dh-gateway.yaml"
