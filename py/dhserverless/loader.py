# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Finding the handler and building what it is called with."""

import datetime
import importlib

from dhserverless.types import Event, TriggerInfo, decode_body


#: Interfaces whose events give header values as bytes. An ext_proc function
#: has always received them so, and decodes them itself.
BYTES_HEADERS = frozenset(["extproc"])


def load_handler(reference):
    """Import "module:function" and return (handler, init_context or None)."""
    module_name, separator, function_name = reference.partition(":")
    if not separator or not module_name or not function_name:
        raise ValueError('handler must be "module:function", got %r' % reference)
    module = importlib.import_module(module_name)
    try:
        handler = getattr(module, function_name)
    except AttributeError:
        raise AttributeError("module %r has no function %r" % (module_name, function_name))
    if not callable(handler):
        raise TypeError("%s is not a function" % reference)
    return handler, getattr(module, "init_context", None)


def load_hook(reference, name):
    """Return the function called name of the handler's module, or None. The
    module is one that load_handler has imported."""
    module = importlib.import_module(reference.partition(":")[0])
    hook = getattr(module, name, None)
    return hook if callable(hook) else None


def build_event(header, body):
    """Build the Event of an "event" frame."""
    content_type = header.get("content_type") or ""
    timestamp = header.get("ts")
    kind = header.get("kind", "")
    headers = header.get("headers") or {}
    if kind in BYTES_HEADERS:
        headers = {name: value.encode("utf-8") for name, value in headers.items()}
    return Event(
        body=decode_body(body, content_type, header.get("has_body", True)),
        content_type=content_type,
        trigger=TriggerInfo(kind, header.get("name", "")),
        fields=header.get("fields") or {},
        headers=headers,
        _id=header.get("id"),
        method=header.get("method") or "",
        path=header.get("path") or "",
        size=len(body),
        timestamp=datetime.datetime.fromtimestamp(timestamp / 1000.0, datetime.timezone.utc) if timestamp else None,
        url=header.get("url") or "",
    )


def parse_traceparent(value):
    """Return (trace id, span id) of a W3C traceparent, or None."""
    parts = (value or "").split("-")
    if len(parts) == 4 and len(parts[1]) == 32 and len(parts[2]) == 16:
        return parts[1], parts[2]
    return None
