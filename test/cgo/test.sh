#!/bin/sh
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# Builds the gateway with everything it does through cgo and tests it: the TVM
# workload against the real runtime and compiled models, the H.264 decoder,
# and the whole end-to-end suite against that executable. It runs in the image
# of Dockerfile.gateway-cgo, with the repository at /src (test/cgo/README.md).
set -eu

: "${TVM_VERSION:?run this in the image of Dockerfile.gateway-cgo}"
: "${TVM_GIT_COMMIT:?run this in the image of Dockerfile.gateway-cgo}"

# the image is built for one TVM release: the one this source pins
if ! grep -qF "\"tvm_commit\": \"$TVM_GIT_COMMIT\"" images/tvm/release-images.json; then
    echo "the image has TVM $TVM_VERSION ($TVM_GIT_COMMIT), which is not what images/tvm/release-images.json pins: build it again" >&2
    exit 1
fi

TAGS="tvm openh264"
TVM_PACKAGE=github.com/scc-digitalhub/digitalhub-serverless/pkg/workload/tvm
# a model is served only by the runtime it was compiled for
LDFLAGS="-X $TVM_PACKAGE.runtimeTVMVersion=$TVM_VERSION -X $TVM_PACKAGE.runtimeTVMGitCommit=$TVM_GIT_COMMIT"
GATEWAY="${TMPDIR:-/tmp}/dhgateway-cgo"

echo "== vet =="
go vet -tags "$TAGS" ./cmd/dhgateway/ ./pkg/workload/tvm/... ./pkg/iface/rtsp/ ./pkg/iface/openinference/

echo "== build =="
go build -race -tags "$TAGS" -ldflags "$LDFLAGS" -o "$GATEWAY" ./cmd/dhgateway
"$GATEWAY" version

echo "== packages that use cgo =="
TVM_TEST_MODEL="$DH_TEST_TVM_MODEL_DIR/increment/model.so" \
    go test -count=1 -race -tags "$TAGS" -ldflags "$LDFLAGS" \
    ./pkg/workload/tvm/... ./pkg/iface/rtsp/ ./pkg/iface/openinference/

echo "== end to end, against the gateway built here =="
DH_TEST_GATEWAY="$GATEWAY" go test -count=1 -race ./cmd/dhgateway/
echo "== done =="
