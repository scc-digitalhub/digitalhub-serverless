# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""How the value a handler returns becomes a response.

The rules are recorded from the previous processor by test/behaviour. The one
deliberate difference: a list is sent as JSON.
"""

import inspect
import json

from dhserverless.types import Response

TEXT = "text/plain"
JSON = "application/json"


def is_stream(output):
    """True when the handler returned a generator, whose items are sent as they come."""
    if isinstance(output, Response):
        output = output.body
    return inspect.isgenerator(output) or inspect.isasyncgen(output)


def _body_bytes(body):
    if body is None:
        return b""
    if isinstance(body, (bytes, bytearray, memoryview)):
        return bytes(body)
    if isinstance(body, str):
        return body.encode("utf-8")
    return str(body).encode("utf-8")


def to_chunk(item):
    """Encode one item of a streamed response."""
    if isinstance(item, Response):
        item = item.body
    if isinstance(item, (dict, list)):
        return json.dumps(item).encode("utf-8")
    return _body_bytes(item)


def stream_head(output):
    """Return (status, content type, headers) of a streamed response."""
    if isinstance(output, Response):
        return int(output.status_code), output.content_type, _headers(output.headers)
    return 200, TEXT, {}


def _headers(headers):
    return {str(name): str(value) for name, value in (headers or {}).items()}


def to_response(output):
    """Return (status, content type, headers, body bytes) for a handler output."""
    if isinstance(output, str):
        return 200, TEXT, {}, output.encode("utf-8")

    if isinstance(output, tuple) and len(output) == 2:
        status, body = output
        if isinstance(body, str):
            return int(status), TEXT, {}, body.encode("utf-8")
        if isinstance(body, (bytes, bytearray, memoryview)):
            return int(status), TEXT, {}, bytes(body)
        return int(status), JSON, {}, json.dumps(body).encode("utf-8")

    if isinstance(output, (dict, list)):
        return 200, JSON, {}, json.dumps(output).encode("utf-8")

    if isinstance(output, Response) or _looks_like_response(output):
        headers = _headers(getattr(output, "headers", None))
        status = int(getattr(output, "status_code", 200) or 200)
        if isinstance(output.body, (dict, list)):
            return status, JSON, headers, json.dumps(output.body).encode("utf-8")
        content_type = getattr(output, "content_type", None) or TEXT
        return status, content_type, headers, _body_bytes(output.body)

    if isinstance(output, (bytes, bytearray, memoryview)):
        return 200, TEXT, {}, bytes(output)
    # None, numbers and anything else: the value as text, "None" included
    return 200, TEXT, {}, str(output).encode("utf-8")


def _looks_like_response(output):
    """Accept response objects of other libraries by shape, not by class."""
    return hasattr(output, "status_code") and hasattr(output, "body")
