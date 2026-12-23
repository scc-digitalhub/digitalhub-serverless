#!/bin/bash

# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Get current dir. Should be project root
CURRENT_DIR=$(pwd)

# the function, and the worker package of this repository
export PYTHONPATH=$CURRENT_DIR/test/openinference:$CURRENT_DIR/py${PYTHONPATH:+:$PYTHONPATH}
echo "PYTHONPATH: $PYTHONPATH"

echo "Starting the openinference interface test..."
echo "REST API will be available at: http://localhost:8080/v2/"
echo "gRPC API will be available at: localhost:9000"
echo ""
echo "Test endpoints:"
echo "  - Health: curl http://localhost:8080/v2/health/live"
echo "  - Metadata: curl http://localhost:8080/v2/models/test-model"
echo ""

go run ./cmd/dhgateway run --config ${CURRENT_DIR}/test/openinference/dh-gateway.yaml
