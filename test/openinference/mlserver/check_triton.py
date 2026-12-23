# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0
"""
Triton's clients against MLServer through the gateway: a client of another
vendor than the server. Run by run.sh, in a process of its own: Triton's
client and the stubs of this repository define the same protocol file.
"""

import sys

import numpy as np
import tritonclient.grpc as triton_grpc
import tritonclient.http as triton_http

GATEWAY_REST, GATEWAY_GRPC = "127.0.0.1:18180", "127.0.0.1:18190"
failures = []


def check(condition, what):
    print(("ok      " if condition else "FAILED  ") + what)
    if not condition:
        failures.append(what)


values = np.array([[1.5, 2.5, 3.5]], dtype=np.float32)
client = triton_grpc.InferenceServerClient(GATEWAY_GRPC)
tensor = triton_grpc.InferInput("x", [1, 3], "FP32")
tensor.set_data_from_numpy(values)
check(client.is_server_ready() and client.is_model_ready("echo"), "Triton's gRPC client sees the server and the model ready")
check(np.array_equal(client.infer("echo", [tensor]).as_numpy("out_x"), values), "Triton's gRPC client infers")
client = triton_http.InferenceServerClient(GATEWAY_REST)
tensor = triton_http.InferInput("x", [1, 3], "FP32")
tensor.set_data_from_numpy(values, binary_data=False)
answer = client.infer("echo", [tensor], outputs=[triton_http.InferRequestedOutput("out_x", binary_data=False)])
check(np.array_equal(answer.as_numpy("out_x"), values), "Triton's HTTP client infers")
# the binary data extension: tensors as bytes after the JSON, which the gateway relays without reading
tensor = triton_http.InferInput("x", [1, 3], "FP32")
tensor.set_data_from_numpy(values, binary_data=True)
try:
    answer = client.infer("echo", [tensor], outputs=[triton_http.InferRequestedOutput("out_x", binary_data=True)])
    check(np.array_equal(answer.as_numpy("out_x"), values), "Triton's HTTP client infers with binary data")
except Exception as error:  # the server may not have the extension
    print("skipped the binary data extension: the server answers", str(error)[:120])

sys.exit(1 if failures else 0)
