# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0
"""
The same requests to MLServer directly and through the gateway, over REST and
gRPC. Run by run.sh.
"""

import struct
import sys
from pathlib import Path

import grpc
import requests

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import grpc_service_pb2 as pb  # noqa: E402
import grpc_service_pb2_grpc as pb_grpc  # noqa: E402

DIRECT_REST, DIRECT_GRPC = "http://127.0.0.1:18185", "127.0.0.1:18186"
GATEWAY_REST, GATEWAY_GRPC = "http://127.0.0.1:18180", "127.0.0.1:18190"
failures = []


def check(condition, what):
    print(("ok      " if condition else "FAILED  ") + what)
    if not condition:
        failures.append(what)


def rest(method, path, **options):
    answers = []
    for base in (DIRECT_REST, GATEWAY_REST):
        response = requests.request(method, base + path, timeout=30, **options)
        answers.append((response.status_code, response.headers.get("content-type"), response.content,
                        response.headers.get("x-dh-gateway-error")))
    return answers


INFER = {"id": "r1", "inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 3], "data": [1.5, 2.5, 3.5]},
                               {"name": "text", "datatype": "BYTES", "shape": [2], "data": ["one", "two"]}]}
for method, path, body in (
    ("POST", "/v2/models/echo/infer", INFER),
    ("POST", "/v2/models/echo/versions/v1/infer", INFER),
    ("POST", "/v2/models/echo/infer", {"inputs": [{"name": "fail", "datatype": "FP32", "shape": [1], "data": [1]}]}),
    ("POST", "/v2/models/no-such-model/infer", INFER),
    ("GET", "/v2/models/echo", None),
    ("GET", "/v2/models/echo/ready", None),
    ("GET", "/v2/health/live", None),
    ("GET", "/v2/health/ready", None),
    ("GET", "/v2", None),
    ("POST", "/v2/repository/index", {}),
    ("GET", "/v2/docs", None),
):
    direct, relayed = rest(method, path, json=body) if body is not None else rest(method, path)
    check(relayed == direct, f"REST {method} {path}: {relayed[0]}, {len(relayed[2])} bytes")

# gRPC, with the tensor as raw bytes
raw = struct.pack("<3f", 1.5, 2.5, 3.5)
request = pb.ModelInferRequest(model_name="echo", id="r2", inputs=[
    pb.ModelInferRequest.InferInputTensor(name="x", datatype="FP32", shape=[1, 3])], raw_input_contents=[raw])
stubs = [pb_grpc.GRPCInferenceServiceStub(grpc.insecure_channel(target)) for target in (DIRECT_GRPC, GATEWAY_GRPC)]
direct, relayed = (stub.ModelInfer(request, timeout=30) for stub in stubs)
check(relayed == direct and relayed.outputs[0].name == "out_x", "gRPC ModelInfer is answered the same")
for name, message in (("ServerLive", pb.ServerLiveRequest()), ("ServerReady", pb.ServerReadyRequest()),
                      ("ServerMetadata", pb.ServerMetadataRequest()), ("ModelReady", pb.ModelReadyRequest(name="echo")),
                      ("ModelMetadata", pb.ModelMetadataRequest(name="echo"))):
    direct, relayed = (getattr(stub, name)(message, timeout=30) for stub in stubs)
    check(relayed == direct, f"gRPC {name} is answered the same")


def failure(stub, message):
    try:
        stub.ModelInfer(message, timeout=30)
        return None
    except grpc.RpcError as error:
        return error.code(), error.details(), dict(error.trailing_metadata()).get("x-dh-gateway-error")


unknown = pb.ModelInferRequest(model_name="no-such-model", inputs=request.inputs, raw_input_contents=[raw])
direct, relayed = (failure(stub, unknown) for stub in stubs)
check(relayed == direct and relayed is not None, f"a gRPC error of the server is its own: {relayed}")

sys.exit(1 if failures else 0)
