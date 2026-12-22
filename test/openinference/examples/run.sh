#!/bin/bash

# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Runs one example service in the foreground, for manual testing:
#
#   test/openinference/examples/run.sh tensor_echo|linear_classifier|text_service
#
# PYTHON selects the interpreter running the handler (needs nuclio-sdk, msgpack
# and numpy; see ../integration/requirements.txt). Defaults to python3.

set -euo pipefail

EXAMPLES="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPOSITORY="$(cd "$EXAMPLES/../../.." && pwd)"
SERVICE="${1:-}"

if [[ -z "$SERVICE" || ! -f "$EXAMPLES/$SERVICE/processor.yaml" ]]; then
    echo "usage: $0 <service>, one of:" >&2
    for config in "$EXAMPLES"/*/processor.yaml; do
        echo "  $(basename "$(dirname "$config")")" >&2
    done
    exit 2
fi

# Without cgo the processor builds without the TVM runtime, which needs TVM's
# native libraries.
BINARY="$(mktemp -d)/processor"
(cd "$REPOSITORY" && CGO_ENABLED=0 go build -o "$BINARY" ./cmd/processor)

export PYTHONPATH="$EXAMPLES/$SERVICE"
export NUCLIO_PYTHON_WRAPPER_PATH="$EXAMPLES/../../nuclio-wrapper/_nuclio_wrapper.py"
export NUCLIO_PYTHON_EXE_PATH="${PYTHON:-python3}"

grep -E "model_name|rest_port|grpc_port" "$EXAMPLES/$SERVICE/processor.yaml" | sed 's/^ */  /'
exec "$BINARY" --config "$EXAMPLES/$SERVICE/processor.yaml" --platform-config "$EXAMPLES/platform.yaml"
