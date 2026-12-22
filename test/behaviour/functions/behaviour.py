# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Function used by the behaviour tests of the Python handler API.

It imports nothing from the serving implementation, so the same file runs
under every target. The route is the request path.
"""

import time

INIT_CALLS = 0

LOGGER_METHODS = [
    "debug",
    "info",
    "warn",
    "error",
    "debug_with",
    "info_with",
    "warn_with",
    "error_with",
]


def init_context(context):
    global INIT_CALLS
    INIT_CALLS += 1
    setattr(context, "greeting", "set by init_context")


def _text(value):
    """Describe a body in a JSON-serializable way, keeping its type visible."""
    if isinstance(value, (bytes, bytearray)):
        return bytes(value).decode("latin-1")
    return value


def _event(context, event):
    headers = {
        key: value
        for key, value in dict(event.headers).items()
        if key.lower().startswith("x-test")
    }
    return {
        "method": event.method,
        "path": event.path,
        "content_type": event.content_type,
        "body_type": type(event.body).__name__,
        "body": _text(event.body),
        "fields": {key: _text(value) for key, value in dict(event.fields).items()},
        "headers": headers,
        "trigger_kind": event.trigger.kind,
        "has_id": bool(event.id),
        "timestamp_type": type(event.timestamp).__name__,
        "get_header": _text(event.get_header("X-Test-One")),
    }


def _context(context, event):
    for name in ("debug", "info", "warn", "error"):
        getattr(context.logger, name)("behaviour test log line")
    context.logger.info_with("behaviour test log line", key="value")
    return {
        "greeting": getattr(context, "greeting", None),
        "init_calls": INIT_CALLS,
        "worker_id": context.worker_id,
        "logger_methods": [
            name for name in LOGGER_METHODS if callable(getattr(context.logger, name, None))
        ],
        "has_response": callable(context.Response),
        "has_user_data": hasattr(context, "user_data"),
    }


def _slow(context, event):
    time.sleep(float(_text(dict(event.fields).get("ms", 500))) / 1000)
    return "slow done"


def _raise(context, event):
    raise ValueError("boom")


ROUTES = {
    "/": lambda context, event: "ready",
    "/return/str": lambda context, event: "hello",
    "/return/bytes": lambda context, event: b"\x00\x01binary\xff",
    "/return/dict": lambda context, event: {"a": 1, "b": [1, 2], "c": {"d": None}},
    "/return/list": lambda context, event: [1, "two", {"three": 3}],
    "/return/tuple": lambda context, event: (201, "created"),
    "/return/tuple-dict": lambda context, event: (202, {"accepted": True}),
    "/return/none": lambda context, event: None,
    "/return/int": lambda context, event: 42,
    "/return/empty-str": lambda context, event: "",
    "/return/response": lambda context, event: context.Response(
        body="teapot",
        headers={"X-Test-Reply": "yes"},
        content_type="text/x-custom",
        status_code=418,
    ),
    "/return/response-dict": lambda context, event: context.Response(
        body={"k": "v"},
        headers={},
        content_type="application/json",
        status_code=200,
    ),
    "/return/response-bytes": lambda context, event: context.Response(
        body=b"\x00\x01binary\xff",
        headers={},
        content_type="application/octet-stream",
        status_code=200,
    ),
    "/return/response-defaults": lambda context, event: context.Response(body="defaults"),
    "/event": _event,
    "/context": _context,
    "/slow": _slow,
    "/raise": _raise,
}


def handler(context, event):
    route = ROUTES.get(event.path)
    if route is None:
        return context.Response(
            body="unknown path " + str(event.path),
            headers={},
            content_type="text/plain",
            status_code=404,
        )
    return route(context, event)
