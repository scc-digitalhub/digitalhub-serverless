#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
Linear classifier service: a small numpy model with a fixed weight matrix that
classifies 4 features into 3 classes, in the style of the iris dataset.

Input:
  features       FP32  [N, 4]   flat or nested
Outputs:
  logits         FP32  [N, 3]   nested (ndarray.tolist())
  probabilities  FP16  [N, 3]   gRPC clients receive it in raw_output_contents
  label          INT64 [N]
  label_name     BYTES [N]      plain UTF-8 strings
Parameters:
  temperature    softmax temperature (default 1.0), echoed in the response

Numpy results are converted with .tolist() before returning: numpy scalars and
arrays are not JSON, and nuclio would encode them as their repr string.
"""

import json

import numpy as np

LABELS = ["setosa", "versicolor", "virginica"]
WEIGHTS = np.array(
    [
        [0.42, 0.10, -0.52],
        [0.97, -0.33, -0.64],
        [-2.45, 0.11, 2.34],
        [-1.06, -0.84, 1.90],
    ],
    dtype=np.float32,
)
BIAS = np.array([5.26, 7.48, -1.74], dtype=np.float32)


def predict(features, temperature=1.0):
    """Logits, FP16 probabilities and labels for an [N, 4] FP32 array."""
    logits = features @ WEIGHTS + BIAS
    scaled = logits / np.float32(temperature)
    exp = np.exp(scaled - scaled.max(axis=1, keepdims=True))
    probabilities = (exp / exp.sum(axis=1, keepdims=True)).astype(np.float16)
    labels = logits.argmax(axis=1).astype(np.int64)
    return logits, probabilities, labels


def error(context, status, message):
    return context.Response(body={"error": message}, content_type="application/json", status_code=status)


def handler(context, event):
    request = event.body if isinstance(event.body, dict) else json.loads(event.body)
    inputs = {tensor["name"]: tensor for tensor in request.get("inputs", [])}
    features = inputs.get("features")
    if features is None:
        return error(context, 400, "missing input 'features'")
    if features["datatype"] != "FP32":
        return error(context, 400, f"'features' must be FP32, got {features['datatype']}")
    shape = features["shape"]
    if len(shape) != 2 or shape[1] != 4:
        return error(context, 400, f"'features' must have shape [N, 4], got {shape}")

    temperature = float((request.get("parameters") or {}).get("temperature", 1.0))
    if temperature <= 0:
        return error(context, 400, "temperature must be positive")

    x = np.asarray(features["data"], dtype=np.float32).reshape(shape)
    logits, probabilities, labels = predict(x, temperature)
    n = int(x.shape[0])

    outputs = [
        {"name": "logits", "datatype": "FP32", "shape": [n, 3], "data": logits.tolist()},
        {"name": "probabilities", "datatype": "FP16", "shape": [n, 3], "data": probabilities.tolist()},
        {"name": "label", "datatype": "INT64", "shape": [n], "data": labels.tolist()},
        {"name": "label_name", "datatype": "BYTES", "shape": [n], "data": [LABELS[i] for i in labels]},
    ]
    requested = {output["name"] for output in request.get("outputs") or []}
    if requested:
        outputs = [output for output in outputs if output["name"] in requested]

    return {
        "id": request.get("id", ""),
        "parameters": {"temperature": temperature},
        "outputs": outputs,
    }
