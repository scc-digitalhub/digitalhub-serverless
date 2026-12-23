#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
Tensor echo service: returns every input tensor unchanged, under the same name.

It exercises the whole conversion path for every datatype: the trigger turns
gRPC/REST tensors into JSON for this function and converts the reply back, so
what the client gets must equal what it sent. Outputs are always re-nested
following their shape, so gRPC clients also exercise the flattening of nested data.

Request parameters are echoed as response parameters. The "op" parameter
selects other behaviours used by the integration tests:

  op=log            float tensors are replaced by numpy.log of their values
                    (non-finite results travel as "NaN"/"Infinity" strings)
  op=numpy_scalars  float tensors are returned as numpy scalars, a common
                    mistake: they are not JSON, and the request fails
  op=bad_request    answers 400 with a protocol error body
  op=raise          raises an exception
"""

import json
import math

import numpy as np

FLOAT_TYPES = {"FP16", "BF16", "FP32", "FP64"}


def flatten(data):
    """Elements of flat, nested or scalar tensor data, in row-major order."""
    if isinstance(data, list):
        for element in data:
            yield from flatten(element)
    elif data is not None:
        yield data


def nest(flat, shape):
    """Nest a flat list following shape (an empty shape is a scalar)."""
    if not shape:
        return flat[0]
    if len(shape) == 1:
        return list(flat)
    step = math.prod(shape[1:])
    return [nest(flat[i * step:(i + 1) * step], shape[1:]) for i in range(shape[0])]


def echo(tensor, op):
    flat = list(flatten(tensor.get("data")))
    if tensor["datatype"] in FLOAT_TYPES:
        if op == "log":
            with np.errstate(divide="ignore", invalid="ignore"):
                flat = np.log(np.asarray([float(v) for v in flat], dtype=np.float64)).tolist()
        elif op == "numpy_scalars":
            flat = [np.float32(v) for v in flat]
    output = {
        "name": tensor["name"],
        "datatype": tensor["datatype"],
        "shape": tensor["shape"],
        "data": nest(flat, tensor["shape"]),
    }
    if tensor.get("parameters"):
        # Keeps "content_type": "base64" on binary BYTES, so they go back as bytes.
        output["parameters"] = tensor["parameters"]
    return output


def handler(context, event):
    request = event.body if isinstance(event.body, dict) else json.loads(event.body)
    parameters = request.get("parameters") or {}
    op = parameters.get("op")

    if op == "bad_request":
        return context.Response(
            body={"error": "bad request requested by the client"},
            content_type="application/json",
            status_code=400,
        )
    if op == "raise":
        raise RuntimeError("failure requested by the client")

    response = {
        "id": request.get("id", ""),
        "outputs": [echo(tensor, op) for tensor in request.get("inputs", [])],
    }
    if parameters:
        response["parameters"] = parameters
    # A dict is written as JSON for the function. Values that are not finite
    # come out as the bare words NaN and Infinity, as Python writes them; the
    # interface reads them as the "NaN" and "Infinity" strings of the protocol.
    return response
