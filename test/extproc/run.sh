#!/bin/bash
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Runs the external processor of this scenario under the gateway. From the
# repository root:
#
#     sh ./test/extproc/run.sh
#
# Envoy and the upstream service are in envoy-compose/. The function runs with
# the python3 of PATH, or with the interpreter that DH_PYTHON names.

# get current dir. Should be project root
CURRENT_DIR=$(pwd)

# the function, and the worker package of this repository
export PYTHONPATH=$CURRENT_DIR/test/extproc:$CURRENT_DIR/py${PYTHONPATH:+:$PYTHONPATH}
echo "PYTHONPATH: $PYTHONPATH"

go run ./cmd/dhgateway run --config ${CURRENT_DIR}/test/extproc/dh-gateway.yaml
