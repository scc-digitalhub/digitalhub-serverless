# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""The conformance function of the worker protocol, as a Python handler: what
the reference worker, dhserverless, runs when the conformance suite is run
against it. README.md says what the function does for each path."""

import time

from dhserverless.types import current_trace


def handler(context, event):
    path = event.path
    if path == "/echo":
        body = event.body if isinstance(event.body, (bytes, bytearray)) else b""
        return context.Response(
            body=body,
            content_type=event.content_type or "application/octet-stream",
            headers={"X-Conformance": "echo"},
        )
    if path == "/status":
        code = int(event.fields["code"])
        return context.Response(body="status", status_code=code, headers={"X-Code": str(code)})
    if path == "/stream":
        count = int(event.fields.get("count", 0))
        chunks = ("chunk-%d\n" % index for index in range(count))
        return context.Response(body=chunks, content_type="text/plain", headers={"X-Conformance": "stream"})
    if path == "/fail":
        raise RuntimeError("conformance failure")
    if path == "/sleep":
        time.sleep(int(event.fields.get("ms", 0)) / 1000.0)
        return "slept"
    if path == "/big":
        return "x" * int(event.fields.get("n", 0))
    trace = current_trace.get()
    return {
        "id": event.id,
        "kind": event.trigger.kind,
        "name": event.trigger.name,
        "method": event.method,
        "path": event.path,
        "url": event.url,
        "headers": event.headers,
        "fields": event.fields,
        "content_type": event.content_type,
        "ts": int(round(event.timestamp.timestamp() * 1000)),
        "trace_id": trace[0] if trace else "",
        "has_body": event.body is not None,
        "body_length": event.size,
    }
