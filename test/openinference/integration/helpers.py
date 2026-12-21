#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""Conversions between numpy arrays and Open Inference v2 tensors (REST and gRPC)."""

import base64
import struct
import sys
from pathlib import Path

import numpy as np

OPENINFERENCE_DIR = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(OPENINFERENCE_DIR))

import grpc_service_pb2 as pb  # noqa: E402

NUMPY_DTYPES = {
    "BOOL": np.bool_,
    "INT8": np.int8,
    "INT16": np.int16,
    "INT32": np.int32,
    "INT64": np.int64,
    "UINT8": np.uint8,
    "UINT16": np.uint16,
    "UINT32": np.uint32,
    "UINT64": np.uint64,
    "FP16": np.float16,
    "BF16": np.float32,  # numpy has no bfloat16: values are float32 that bfloat16 holds exactly
    "FP32": np.float32,
    "FP64": np.float64,
    "BYTES": np.object_,
}

CONTENTS_FIELDS = {
    "BOOL": "bool_contents",
    "INT8": "int_contents",
    "INT16": "int_contents",
    "INT32": "int_contents",
    "INT64": "int64_contents",
    "UINT8": "uint_contents",
    "UINT16": "uint_contents",
    "UINT32": "uint_contents",
    "UINT64": "uint64_contents",
    "FP32": "fp32_contents",
    "FP64": "fp64_contents",
    "BYTES": "bytes_contents",
}

CONTENT_TYPE = "content_type"
BASE64 = "base64"


def array(values, datatype, shape=None):
    """A numpy array of the datatype, reshaped to shape when given."""
    result = np.array(values, dtype=NUMPY_DTYPES[datatype])
    return result.reshape(shape) if shape is not None else result


# ---------------------------------------------------------------- raw layout


def to_raw(values, datatype):
    """The protocol's raw little-endian layout of an array."""
    flat = np.asarray(values).reshape(-1)
    if datatype == "BYTES":
        out = bytearray()
        for element in flat:
            element = element.encode("utf-8") if isinstance(element, str) else bytes(element)
            out += struct.pack("<I", len(element)) + element
        return bytes(out)
    if datatype == "BF16":
        bits = flat.astype("<f4").view("<u4")
        assert np.all(bits & 0xFFFF == 0), "BF16 test values must be exact"
        return (bits >> 16).astype("<u2").tobytes()
    return flat.astype(np.dtype(NUMPY_DTYPES[datatype]).newbyteorder("<")).tobytes()


def from_raw(raw, datatype, shape):
    if datatype == "BYTES":
        elements, offset = [], 0
        while offset < len(raw):
            (size,) = struct.unpack_from("<I", raw, offset)
            elements.append(raw[offset + 4:offset + 4 + size])
            offset += 4 + size
        return np.array(elements, dtype=np.object_).reshape(shape)
    if datatype == "BF16":
        bits = np.frombuffer(raw, dtype="<u2").astype("<u4") << 16
        return bits.view("<f4").astype(np.float32).reshape(shape)
    return np.frombuffer(raw, dtype=np.dtype(NUMPY_DTYPES[datatype]).newbyteorder("<")).reshape(shape)


# ---------------------------------------------------------------- gRPC


def grpc_parameters(parameters):
    """A dict of Python values as InferParameter messages."""
    result = {}
    for key, value in (parameters or {}).items():
        if isinstance(value, bool):
            result[key] = pb.InferParameter(bool_param=value)
        elif isinstance(value, int) and value > 2**63 - 1:
            result[key] = pb.InferParameter(uint64_param=value)
        elif isinstance(value, int):
            result[key] = pb.InferParameter(int64_param=value)
        elif isinstance(value, float):
            result[key] = pb.InferParameter(double_param=value)
        else:
            result[key] = pb.InferParameter(string_param=value)
    return result


def python_parameters(parameters):
    """InferParameter messages as a dict of Python values."""
    return {key: getattr(value, value.WhichOneof("parameter_choice")) for key, value in parameters.items()}


def grpc_request(model, tensors, raw=False, parameters=None, outputs=None, request_id=""):
    """A ModelInferRequest; tensors is a list of (name, datatype, array)."""
    request = pb.ModelInferRequest(model_name=model, id=request_id, parameters=grpc_parameters(parameters))
    for name, datatype, values in tensors:
        values = np.asarray(values)
        tensor = request.inputs.add(name=name, datatype=datatype, shape=list(values.shape))
        if raw:
            request.raw_input_contents.append(to_raw(values, datatype))
        else:
            flat = values.reshape(-1).tolist()
            if datatype == "BYTES":
                flat = [e.encode("utf-8") if isinstance(e, str) else bytes(e) for e in flat]
            getattr(tensor.contents, CONTENTS_FIELDS[datatype]).extend(flat)
    for name in outputs or []:
        request.outputs.add(name=name)
    return request


def grpc_output(response, name):
    """An output of a ModelInferResponse as a numpy array, from contents or raw."""
    for index, tensor in enumerate(response.outputs):
        if tensor.name != name:
            continue
        shape = list(tensor.shape)
        if response.raw_output_contents:
            assert not tensor.HasField("contents"), "raw responses must not also set contents"
            return from_raw(response.raw_output_contents[index], tensor.datatype, shape)
        values = list(getattr(tensor.contents, CONTENTS_FIELDS[tensor.datatype]))
        return array(values, tensor.datatype, shape)
    raise KeyError(name)


# ---------------------------------------------------------------- REST


def rest_tensor(name, datatype, values, binary=False):
    """A REST input tensor with flat data. BYTES elements are sent as text, or as
    base64 marked by content_type when binary is set."""
    values = np.asarray(values)
    flat = values.reshape(-1).tolist()
    tensor = {"name": name, "datatype": datatype, "shape": list(values.shape)}
    if datatype == "BYTES":
        if binary:
            flat = [base64.b64encode(e).decode("ascii") for e in flat]
            tensor["parameters"] = {CONTENT_TYPE: BASE64}
        else:
            flat = [e.decode("utf-8") if isinstance(e, bytes) else e for e in flat]
    tensor["data"] = flat
    return tensor


def rest_output(response_json, name):
    """An output of a REST response as a numpy array; BYTES elements as bytes."""
    for tensor in response_json["outputs"]:
        if tensor["name"] != name:
            continue
        data = tensor["data"]
        if tensor["datatype"] == "BYTES":
            encoded = (tensor.get("parameters") or {}).get(CONTENT_TYPE) == BASE64
            flat = np.array(data, dtype=np.object_).reshape(-1)
            data = [base64.b64decode(e) if encoded else e.encode("utf-8") for e in flat]
        elif tensor["datatype"] in ("FP16", "BF16", "FP32", "FP64"):
            data = np.array(data, dtype=np.object_).reshape(-1)
            data = [float(e) if isinstance(e, str) else e for e in data]  # "NaN", "Infinity"
        return array(data, tensor["datatype"], tensor["shape"])
    raise KeyError(name)


# ---------------------------------------------------------------- Triton's gRPC client


def require_triton_grpc():
    """Skips the test when tritonclient.grpc is not installed, without importing
    it: its protobuf modules would clash with grpc_service_pb2 in this process."""
    import importlib.util

    import pytest

    if importlib.util.find_spec("tritonclient") is None or importlib.util.find_spec("tritonclient.grpc") is None:
        pytest.skip("tritonclient[grpc] is not installed")


def triton_grpc_infer(target, model, tensors, request_id=""):
    """Runs an inference with tritonclient.grpc in a separate process (see
    triton_grpc_client.py) and returns its result, outputs as numpy arrays.
    tensors is a list of (name, datatype, array)."""
    import json
    import subprocess

    inputs = []
    for name, datatype, values in tensors:
        values = np.asarray(values)
        flat = values.reshape(-1).tolist()
        if datatype == "BYTES":
            flat = [base64.b64encode(e).decode("ascii") for e in flat]
        inputs.append({"name": name, "datatype": datatype, "shape": list(values.shape), "data": flat})
    spec = {"target": target, "model": model, "id": request_id, "inputs": inputs}
    script = Path(__file__).resolve().parent / "triton_grpc_client.py"
    completed = subprocess.run([sys.executable, str(script)], input=json.dumps(spec),
                               capture_output=True, text=True, timeout=120)
    if completed.returncode != 0:
        raise AssertionError(f"tritonclient.grpc failed:\n{completed.stderr}")
    result = json.loads(completed.stdout)
    for name, output in result["outputs"].items():
        data = output["data"]
        if output["datatype"] == "BYTES":
            data = [base64.b64decode(e) for e in data]
        result["outputs"][name] = np.array(data, dtype=np.dtype(output["dtype"])).reshape(output["shape"])
    return result
