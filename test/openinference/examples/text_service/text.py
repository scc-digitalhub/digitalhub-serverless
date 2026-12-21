#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
Text service: a BYTES-centred service.

Input:
  text     BYTES [N]   strings; binary elements arrive base64-encoded, marked by
                       the tensor parameter "content_type": "base64"
Outputs:
  upper    BYTES [N]   upper-cased text (invalid UTF-8 replaced by U+FFFD)
  length   INT32 [N]   length of each element in bytes
  sha256   BYTES [N]   binary SHA-256 digests, returned base64-encoded with
                       "content_type": "base64" so gRPC clients get raw bytes

Empty elements are rejected with a 400 error.
"""

import base64
import hashlib
import json

CONTENT_TYPE = "content_type"
BASE64 = "base64"


def flatten(data):
    if isinstance(data, list):
        for element in data:
            yield from flatten(element)
    elif data is not None:
        yield data


def element_bytes(tensor):
    """The tensor's elements as bytes, decoding base64 when the tensor says so."""
    encoded = (tensor.get("parameters") or {}).get(CONTENT_TYPE) == BASE64
    return [base64.b64decode(e) if encoded else e.encode("utf-8") for e in flatten(tensor["data"])]


def handler(context, event):
    request = event.body if isinstance(event.body, dict) else json.loads(event.body)
    inputs = {tensor["name"]: tensor for tensor in request.get("inputs", [])}
    text = inputs.get("text")
    if text is None or text["datatype"] != "BYTES":
        return context.Response(body={"error": "expected a BYTES input 'text'"},
                                content_type="application/json", status_code=400)

    elements = element_bytes(text)
    for index, element in enumerate(elements):
        if not element:
            return context.Response(body={"error": f"element {index} of 'text' is empty"},
                                    content_type="application/json", status_code=400)

    n = len(elements)
    return {
        "id": request.get("id", ""),
        "outputs": [
            {"name": "upper", "datatype": "BYTES", "shape": [n],
             "data": [e.decode("utf-8", errors="replace").upper() for e in elements]},
            {"name": "length", "datatype": "INT32", "shape": [n], "data": [len(e) for e in elements]},
            {"name": "sha256", "datatype": "BYTES", "shape": [n],
             "parameters": {CONTENT_TYPE: BASE64},
             "data": [base64.b64encode(hashlib.sha256(e).digest()).decode("ascii") for e in elements]},
        ],
    }
