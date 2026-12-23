# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

import io
import json

from dhserverless import convert
from dhserverless.types import Context, Event, Logger, Response, current_trace, decode_body


def test_body_is_decoded_only_for_exact_json_content_type():
    assert decode_body(b'{"a": 1}', "application/json") == {"a": 1}
    assert decode_body(b"[1, 2]", "application/json") == [1, 2]
    assert decode_body(b'"text"', "application/json") == "text"
    assert decode_body(b'{"a": 1}', "application/json; charset=utf-8") == b'{"a": 1}'
    assert decode_body(b"{not json", "application/json") == b"{not json"
    assert decode_body(b"", "application/json") == b""
    assert decode_body(b'{"a": 1}', "") == b'{"a": 1}'
    assert decode_body(b"", "", has_body=False) is None


def test_return_values():
    assert convert.to_response("hello") == (200, "text/plain", {}, b"hello")
    assert convert.to_response(b"\x00\xff") == (200, "text/plain", {}, b"\x00\xff")
    assert convert.to_response(None) == (200, "text/plain", {}, b"None")
    assert convert.to_response(42) == (200, "text/plain", {}, b"42")
    assert convert.to_response((201, "created")) == (201, "text/plain", {}, b"created")
    status, content_type, _, body = convert.to_response((202, {"accepted": True}))
    assert (status, content_type, json.loads(body)) == (202, "application/json", {"accepted": True})
    status, content_type, _, body = convert.to_response({"a": [1, 2]})
    assert (status, content_type, json.loads(body)) == (200, "application/json", {"a": [1, 2]})
    # a list is JSON: the deliberate difference from the previous processor
    status, content_type, _, body = convert.to_response([1, "two"])
    assert (status, content_type, json.loads(body)) == (200, "application/json", [1, "two"])


def test_response_objects():
    response = Response(body="teapot", headers={"X-A": 1}, content_type="text/x-custom", status_code=418)
    assert convert.to_response(response) == (418, "text/x-custom", {"X-A": "1"}, b"teapot")
    assert convert.to_response(Response(body="defaults")) == (200, "text/plain", {}, b"defaults")
    status, content_type, _, body = convert.to_response(Response(body={"k": "v"}, content_type="text/plain"))
    assert (status, content_type, json.loads(body)) == (200, "application/json", {"k": "v"})
    assert convert.to_response(Response(body=b"\x00", content_type="application/octet-stream"))[3] == b"\x00"


def test_a_response_of_another_library_is_accepted_by_shape():
    class Foreign(object):
        body = "x"
        status_code = 202
        headers = {}
        content_type = "text/x-foreign"

    assert convert.to_response(Foreign()) == (202, "text/x-foreign", {}, b"x")


def test_event_and_context_members():
    event = Event(headers={"X-Test-One": "1"}, fields={"a": "1"})
    assert event.get_header("X-Test-One") == "1"
    assert event.get_header("x-test-one") == "1"
    assert event.get_header("missing") is None
    context = Context(worker_id=3)
    assert context.worker_id == "3"
    assert context.Response is Response
    context.user_data.counter = 1
    for name in ("debug", "info", "warn", "warning", "error", "debug_with", "info_with", "warn_with", "error_with"):
        assert callable(getattr(context.logger, name))


def test_logger_writes_json_lines_with_the_trace():
    stream = io.StringIO()
    logger = Logger(level="debug", stream=stream, worker_id="1")
    token = current_trace.set(("a" * 32, "b" * 16))
    try:
        logger.info_with("handled %s", "it", status=200)
    finally:
        current_trace.reset(token)
    record = json.loads(stream.getvalue())
    assert record["msg"] == "handled it"
    assert record["level"] == "INFO"
    assert record["worker_id"] == "1"
    assert record["status"] == 200
    assert record["trace_id"] == "a" * 32 and record["span_id"] == "b" * 16


def test_logger_respects_the_level():
    stream = io.StringIO()
    Logger(level="warn", stream=stream).info("hidden")
    assert stream.getvalue() == ""


def test_extproc_events_give_header_values_as_bytes():
    from dhserverless import loader

    frame = {"t": "event", "id": "1", "kind": "extproc", "name": "guard", "headers": {"processing-phase": "2"},
             "content_type": "", "ts": 1767225600000}
    event = loader.build_event(frame, b"body")
    assert event.headers == {"processing-phase": b"2"}
    assert event.get_header("processing-phase") == b"2"
    # the other interfaces give text
    assert loader.build_event(dict(frame, kind="http"), b"").headers == {"processing-phase": "2"}
