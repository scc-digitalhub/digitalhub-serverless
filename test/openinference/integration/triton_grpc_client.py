#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
Runs one inference with Triton's gRPC client (tritonclient.grpc) and prints the
result as JSON.

It runs in its own process: tritonclient's generated protobuf modules and this
repository's (grpc_service_pb2) both define grpc_service.proto and the
inference.* messages, which protobuf allows only once per process.

Input (stdin):  {"target", "model", "id", "inputs": [{"name", "datatype", "shape", "data"}]}
                BYTES data is a list of base64 strings.
Output (stdout): {"live", "ready", "model_ready", "metadata", "id", "parameters",
                  "outputs": {name: {"datatype", "shape", "dtype", "data"}}}
                BYTES data is a list of base64 strings.
"""

import base64
import json
import sys

import numpy as np
import tritonclient.grpc as tritongrpc
from google.protobuf import json_format
from tritonclient.utils import triton_to_np_dtype


def to_numpy(tensor):
    if tensor["datatype"] == "BYTES":
        values = [base64.b64decode(e) for e in tensor["data"]]
        return np.array(values, dtype=np.object_).reshape(tensor["shape"])
    return np.array(tensor["data"], dtype=triton_to_np_dtype(tensor["datatype"])).reshape(tensor["shape"])


def main():
    spec = json.load(sys.stdin)
    client = tritongrpc.InferenceServerClient(spec["target"])
    result = {
        "live": client.is_server_live(),
        "ready": client.is_server_ready(),
        "model_ready": client.is_model_ready(spec["model"]),
        "metadata": client.get_model_metadata(spec["model"], as_json=True),
    }

    inputs = []
    for tensor in spec["inputs"]:
        values = to_numpy(tensor)
        infer_input = tritongrpc.InferInput(tensor["name"], list(values.shape), tensor["datatype"])
        infer_input.set_data_from_numpy(values)  # always raw_input_contents
        inputs.append(infer_input)
    response = client.infer(spec["model"], inputs, request_id=spec.get("id", ""))

    message = response.get_response()
    result["id"] = message.id
    result["parameters"] = json_format.MessageToDict(message)["parameters"] if message.parameters else {}
    result["outputs"] = {}
    for output in message.outputs:
        values = response.as_numpy(output.name)
        flat = values.reshape(-1).tolist()
        if output.datatype == "BYTES":
            flat = [base64.b64encode(e).decode("ascii") for e in flat]
        result["outputs"][output.name] = {
            "datatype": output.datatype,
            "shape": list(values.shape),
            "dtype": str(values.dtype),
            "data": flat,
        }
    client.close()
    json.dump(result, sys.stdout)


if __name__ == "__main__":
    main()
