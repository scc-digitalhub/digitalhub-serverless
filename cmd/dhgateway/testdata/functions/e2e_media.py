# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handlers of the end-to-end tests of the mjpeg, rtsp and websocket interfaces."""

import json
import time


def describe(context, event):
    """Say what the function was given, for the sink to pass on."""
    body = event.body
    return context.Response(
        body=json.dumps({
            "body_type": type(body).__name__,
            "size": len(body),
            "start": list(body[:8]),
            "content_type": event.content_type,
            "method": event.method,
            "path": event.path,
            "url": event.url,
            "fields": event.fields,
            "field_types": {name: type(value).__name__ for name, value in event.fields.items()},
            "trigger": [event.trigger.kind, event.trigger.name],
            "timestamp": event.timestamp.isoformat(),
            "worker": context.worker_id,
        }),
        headers={},
        content_type="application/json",
        status_code=200,
    )


def same(context, event):
    """A frame goes out as it came in."""
    return context.Response(body=event.body, headers={}, content_type="image/jpeg", status_code=200)


def slow(context, event):
    """Takes longer than a camera waits between two frames."""
    time.sleep(0.2)
    return context.Response(body=event.body, headers={}, content_type="image/jpeg", status_code=200)


def picky(context, event):
    """Answers some frames, fails on others and has nothing to say to the rest."""
    text = event.body.decode("utf-8")
    if "raise" in text:
        raise ValueError("this frame cannot be processed")
    if "refuse" in text:
        return context.Response(body="not this one", headers={}, content_type="text/plain", status_code=422)
    if "silent" in text:
        return context.Response(body="", headers={}, content_type="text/plain", status_code=200)
    return "saw " + text


def acknowledge(context, event):
    """A function of the websocket interface as they are written today: the
    body is bytes, the answer a string."""
    raw = event.body
    try:
        text = raw.decode("utf-8")
    except Exception:
        return bytes(reversed(raw))
    if text == "who":
        return json.dumps({"connection": event.fields.get("connection"), "method": event.method, "trigger": event.trigger.kind})
    if text == "fail":
        raise RuntimeError("no answer to this")
    return "ACK: " + text
