# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""What a handler receives and returns: Context, Event, Response, Logger.

The members and their behaviour are those functions written for the previous
processor rely on; they are pinned down by test/behaviour.
"""

import contextvars
import datetime
import json
import os
import sys
import threading
import types as _types

#: Trace of the event being handled: (trace id, span id) or None.
current_trace = contextvars.ContextVar("dhserverless_trace", default=None)

_LEVELS = {"debug": 10, "info": 20, "warn": 30, "warning": 30, "error": 40}


class Logger(object):
    """Writes one JSON object per line on standard output."""

    def __init__(self, level=None, stream=None, **bound):
        level = (level or os.environ.get("DH_LOG_LEVEL") or "info").lower()
        self._threshold = _LEVELS.get(level, 20)
        self._stream = stream
        self._bound = bound
        self._lock = threading.Lock()

    def _log(self, level, message, args, fields):
        if _LEVELS[level] < self._threshold:
            return
        if args:
            try:
                message = message % args
            except (TypeError, ValueError):
                message = " ".join([str(message)] + [str(arg) for arg in args])
        record = {
            "time": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="milliseconds"),
            "level": level.upper(),
            "msg": str(message),
        }
        record.update(self._bound)
        trace = current_trace.get()
        if trace:
            record["trace_id"], record["span_id"] = trace
        record.update(fields)
        line = json.dumps(record, default=str, ensure_ascii=False)
        stream = self._stream or sys.stdout
        with self._lock:
            stream.write(line + "\n")
            stream.flush()

    def debug(self, message, *args):
        self._log("debug", message, args, {})

    def info(self, message, *args):
        self._log("info", message, args, {})

    def warn(self, message, *args):
        self._log("warn", message, args, {})

    warning = warn

    def error(self, message, *args):
        self._log("error", message, args, {})

    def debug_with(self, message, *args, **fields):
        self._log("debug", message, args, fields)

    def info_with(self, message, *args, **fields):
        self._log("info", message, args, fields)

    def warn_with(self, message, *args, **fields):
        self._log("warn", message, args, fields)

    warning_with = warn_with

    def error_with(self, message, *args, **fields):
        self._log("error", message, args, fields)


class TriggerInfo(object):
    """The interface an event came from."""

    def __init__(self, kind="", name=""):
        self.kind = kind
        self.name = name


class Event(object):
    """One input for the handler."""

    def __init__(
        self,
        body=None,
        content_type=None,
        trigger=None,
        fields=None,
        headers=None,
        _id=None,
        method=None,
        path=None,
        size=None,
        timestamp=None,
        url=None,
    ):
        self.body = body
        self.content_type = content_type
        self.trigger = trigger or TriggerInfo()
        self.fields = fields or {}
        self.headers = headers or {}
        self.id = _id
        self.method = method
        self.path = path
        self.size = size
        self.timestamp = timestamp or datetime.datetime.now(datetime.timezone.utc)
        self.url = url

    def get_header(self, header_key):
        """Return a header, looked up as written and then without regard to case."""
        value = self.headers.get(header_key)
        if value is None:
            wanted = header_key.lower()
            for name, candidate in self.headers.items():
                if name.lower() == wanted:
                    return candidate
        return value

    def __repr__(self):
        return "Event(id=%r, trigger=%r, method=%r, path=%r)" % (self.id, self.trigger.kind, self.method, self.path)


def decode_body(body, content_type, has_body=True):
    """Give a request body the form a handler expects: None when the request
    had none, the decoded value when the content type is exactly
    application/json and the body parses, bytes otherwise."""
    if not has_body:
        return None
    if content_type == "application/json" and body:
        try:
            return json.loads(body.decode("utf-8"))
        except (UnicodeDecodeError, ValueError):
            pass
    return body


class Response(object):
    """An explicit response: body, headers, content type and status code."""

    def __init__(self, body=None, headers=None, content_type=None, status_code=200):
        self.body = body
        self.headers = headers or {}
        self.content_type = content_type or "text/plain"
        self.status_code = status_code

    def __repr__(self):
        return "Response(status_code=%r, content_type=%r)" % (self.status_code, self.content_type)


class _Platform(object):
    """Calls between functions belonged to the previous platform."""

    def call_function(self, *args, **kwargs):
        raise NotImplementedError("context.platform.call_function is not supported: call the function over HTTP")


class Context(object):
    """What a handler keeps between events. init_context adds attributes to it."""

    def __init__(self, logger=None, worker_id="0", trigger=None):
        self.logger = logger or Logger()
        self.Response = Response
        self.user_data = _types.SimpleNamespace()
        # a string, as it has always been
        self.worker_id = str(worker_id)
        self.trigger = trigger or TriggerInfo()
        self.trigger_name = self.trigger.name
        self.platform = _Platform()
