# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Open Inference handler that stands for a classifier: it receives the input
tensors and answers with 1000 scores. It does no inference, so the benchmark
measures the path of the tensors, not a model."""

import json

SCORES = [round(0.001 * index, 3) for index in range(1000)]


def handler(context, event):
    request = event.body
    if isinstance(request, (bytes, bytearray)):
        request = json.loads(request)
    response = {
        "id": request.get("id", ""),
        "model_name": "bench",
        "model_version": "1",
        "outputs": [{"name": "output", "datatype": "FP32", "shape": [1, 1000], "data": SCORES}],
    }
    return context.Response(
        body=json.dumps(response),
        headers={},
        content_type="application/json",
        status_code=200,
    )
