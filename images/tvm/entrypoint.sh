#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Run the serverless gateway with the TVM workload. A configuration that is
# mounted is used as it is; without one it is written here from the
# environment, which is how CORE configures a tvm+serve run.
set -euo pipefail

GATEWAY=/opt/dh/bin/dhgateway
CFG="${DH_CONFIG:-/etc/dh/dh-gateway.yaml}"
if [ -f "$CFG" ]; then
    echo "[tvm-go-serve] configuration ${CFG}"
    exec "$GATEWAY" run --config "$CFG"
fi

CFG=/tmp/dh-gateway.yaml
MODEL_DIR="${TVM_MODEL_DIR:-/shared/model}"

# The tensors of the v2 metadata endpoints are read from metadata.json by the
# workload itself: nothing of the model is repeated here.
cat > "$CFG" <<EOF
version: 1
name: "${TVM_MODEL_NAME:-model}"
workload:
  kind: tvm
  modelDir: "${MODEL_DIR}"
  workers: ${TVM_SERVE_WORKERS:-1}
interfaces:
  - kind: openinference
    model_name: "${TVM_MODEL_NAME:-model}"
    enable_rest: true
    enable_grpc: true
    rest_port: ${TVM_SERVE_PORT:-8080}
    grpc_port: ${TVM_SERVE_GRPC_PORT:-9000}
EOF

echo "[tvm-go-serve] model=${TVM_MODEL_NAME:-model} dir=${MODEL_DIR} rest=${TVM_SERVE_PORT:-8080} grpc=${TVM_SERVE_GRPC_PORT:-9000} workers=${TVM_SERVE_WORKERS:-1} tvm_threads=${TVM_NUM_THREADS:-default}"
exec "$GATEWAY" run --config "$CFG"
