#!/bin/bash
# Runs this scenario under the gateway (cmd/dhgateway) instead of the
# processor. From the repository root:
#
#     sh ./test/rtsp_audio-webhook/run-gateway.sh
#
# The function runs with the python3 of PATH, or with the interpreter that
# DH_PYTHON names; it needs the packages test_handler.py imports and nothing
# else.

# get current dir. Should be project root
CURRENT_DIR=$(pwd)

# the function, and the worker package of this repository
export PYTHONPATH=$CURRENT_DIR/test/rtsp_audio-webhook:$CURRENT_DIR/py${PYTHONPATH:+:$PYTHONPATH}
echo "PYTHONPATH: $PYTHONPATH"

go run ./cmd/dhgateway run --config ${CURRENT_DIR}/test/rtsp_audio-webhook/dh-gateway.yaml
