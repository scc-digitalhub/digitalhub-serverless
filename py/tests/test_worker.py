# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Runs the worker as the gateway does: a child process on a socket pair."""

import json
import os
import socket
import struct
import subprocess
import sys

import pytest

from conftest import HANDLERS, PACKAGE_ROOT
from dhserverless import protocol


class Gateway(object):
    """The gateway side of the protocol, for tests."""

    def __init__(self, handler, concurrency=1, hello=None, **environment_changes):
        ours, theirs = socket.socketpair()
        environment = dict(os.environ, PYTHONPATH=os.pathsep.join([PACKAGE_ROOT, HANDLERS]))
        environment.update(environment_changes)
        self.process = subprocess.Popen(
            [sys.executable, "-u", "-m", "dhserverless.worker", "--handler", handler, "--fd", str(theirs.fileno()),
             "--concurrency", str(concurrency)],
            pass_fds=[theirs.fileno()], env=environment, stdout=subprocess.PIPE,
        )
        theirs.close()
        self.socket = ours
        self.socket.settimeout(20)
        self.send(dict({"t": "hello", "v": 1, "worker_id": 0}, **(hello or {})))

    def send(self, header, body=b""):
        self.socket.sendall(protocol.encode(header, body))

    def _read(self, count):
        data = b""
        while len(data) < count:
            chunk = self.socket.recv(count - len(data))
            if not chunk:
                raise EOFError("the worker closed the connection")
            data += chunk
        return data

    def receive(self):
        header_length, body_length = struct.unpack(">II", self._read(8))
        return json.loads(self._read(header_length)), self._read(body_length)

    def receive_until(self, kind):
        while True:
            header, body = self.receive()
            if header["t"] == kind:
                return header, body

    def event(self, event_id, path="/", method="GET", body=b"", **extra):
        header = {"t": "event", "id": event_id, "kind": "http", "name": "http", "method": method, "path": path,
                  "url": path, "headers": {}, "fields": {}, "content_type": "", "ts": 1767225600000, "has_body": bool(body)}
        header.update(extra)
        self.send(header, body)

    def stop(self):
        self.send({"t": "stop", "deadline_ms": 1000})
        output = self.process.communicate(timeout=20)[0]
        self.socket.close()
        return self.process.returncode, output.decode()


@pytest.fixture
def gateway(request):
    started = []

    def start(handler, **options):
        instance = Gateway(handler, **options)
        started.append(instance)
        return instance

    yield start
    for instance in started:
        if instance.process.poll() is None:
            instance.process.kill()
            instance.process.wait()


def test_reports_progress_then_ready(gateway):
    worker = gateway("sample:handler")
    stages = []
    while True:
        header, _ = worker.receive()
        if header["t"] == "ready":
            break
        assert header["t"] == "status"
        stages.append(header["stage"])
    assert stages == ["importing", "init_context"]
    assert header["v"] == 1 and header["concurrency"] == 1 and header["pid"] == worker.process.pid
    assert worker.stop()[0] == 0


def test_answers_an_event(gateway):
    worker = gateway("sample:handler")
    worker.receive_until("ready")
    worker.event("1", method="POST", body=b'{"a": 1}', content_type="application/json")
    header, body = worker.receive_until("response")
    assert (header["id"], header["status"], header["content_type"]) == ("1", 200, "application/json")
    assert json.loads(body) == {"greeting": "hello", "worker_id": "0", "method": "POST", "body_type": "dict", "trigger": "http"}
    assert worker.stop()[0] == 0


def test_a_request_without_a_body_gives_none(gateway):
    worker = gateway("sample:handler")
    worker.receive_until("ready")
    worker.event("1")
    assert json.loads(worker.receive_until("response")[1])["body_type"] == "NoneType"
    worker.stop()


def test_a_failing_handler_gives_an_error_and_the_worker_goes_on(gateway):
    worker = gateway("sample:handler")
    worker.receive_until("ready")
    worker.event("1", path="/raise")
    header, _ = worker.receive_until("error")
    assert header["id"] == "1" and header["message"] == "boom" and "ValueError" in header["traceback"]
    worker.event("2")
    assert worker.receive_until("response")[0]["id"] == "2"
    worker.stop()


def test_a_generator_is_streamed(gateway):
    worker = gateway("sample:handler")
    worker.receive_until("ready")
    worker.event("1", path="/stream")
    first, first_body = worker.receive_until("chunk")
    second, second_body = worker.receive_until("chunk")
    end, _ = worker.receive()
    assert (first["status"], first["content_type"], first_body) == (200, "text/plain", b"one,")
    assert "status" not in second and second_body == b"two"
    assert end == {"t": "end", "id": "1"}
    worker.stop()


def test_an_async_generator_in_a_response_is_streamed(gateway):
    worker = gateway("sample:async_stream")
    worker.receive_until("ready")
    worker.event("1")
    first, first_body = worker.receive_until("chunk")
    _, second_body = worker.receive_until("chunk")
    assert (first["status"], first["content_type"], first_body) == (201, "application/x-ndjson", b"a")
    assert json.loads(second_body) == {"b": 1}
    assert worker.receive()[0]["t"] == "end"
    worker.stop()


def test_async_events_interleave(gateway):
    worker = gateway("sample:async_handler", concurrency=4)
    assert worker.receive_until("ready")[0]["concurrency"] == 4
    worker.event("slow", path="/slow", fields={"sleep": 0.3})
    worker.event("fast", path="/fast")
    assert worker.receive_until("response")[0]["id"] == "fast"
    assert worker.receive_until("response")[0]["id"] == "slow"
    worker.stop()


def test_an_async_event_can_be_cancelled(gateway):
    worker = gateway("sample:async_handler", concurrency=2)
    worker.receive_until("ready")
    worker.event("long", fields={"sleep": 30})
    worker.send({"t": "cancel", "id": "long"})
    # a cancelled event still gets its last frame, which frees its slot in the gateway
    header, _ = worker.receive_until("error")
    assert header["id"] == "long" and header["message"] == "cancelled"
    worker.event("next", path="/next")
    header, body = worker.receive_until("response")
    assert header["id"] == "next" and body == b"async /next"
    assert worker.stop()[0] == 0


def test_logs_go_to_standard_output_with_the_trace(gateway):
    worker = gateway("sample:handler")
    worker.receive_until("ready")
    worker.event("1", path="/log", traceparent="00-" + "a" * 32 + "-" + "b" * 16 + "-01")
    worker.receive_until("response")
    _, output = worker.stop()
    record = json.loads([line for line in output.splitlines() if "handling" in line][0])
    assert record["path"] == "/log" and record["trace_id"] == "a" * 32 and record["worker_id"] == "0"


def test_failed_initialisation_is_fatal(gateway):
    worker = gateway("broken_init:handler")
    header, _ = worker.receive_until("fatal")
    assert "init failed" in header["message"] and "RuntimeError" in header["traceback"]
    assert worker.process.wait(timeout=20) == 2


def test_a_missing_handler_is_fatal(gateway):
    worker = gateway("sample:missing")
    assert "missing" in worker.receive_until("fatal")[0]["message"]
    assert worker.process.wait(timeout=20) == 2


def test_the_end_of_the_connection_stops_the_worker(gateway):
    worker = gateway("sample:handler")
    worker.receive_until("ready")
    worker.socket.close()
    assert worker.process.wait(timeout=20) == 0


@pytest.mark.parametrize("handler,concurrency", [("sample:handler", 1), ("sample:handler", 2)])
def test_an_answer_over_the_frame_limit_becomes_an_error(gateway, handler, concurrency):
    # the gateway announces its limit in hello: here a body of at most 4096 bytes
    worker = gateway(handler, concurrency=concurrency, hello={"max_frame": (1 << 20) + 4096})
    worker.receive_until("ready")
    worker.event("big", path="/big", fields={"n": 10000})
    header, _ = worker.receive_until("error")
    assert header["id"] == "big" and "does not fit a frame" in header["message"]
    # the connection is intact and the worker goes on
    worker.event("small", path="/big", fields={"n": 4096})
    header, body = worker.receive_until("response")
    assert header["id"] == "small" and len(body) == 4096
    assert worker.stop()[0] == 0


def test_an_async_function_keeps_the_loop_of_init_context(gateway):
    worker = gateway("async_loop:handler")
    worker.receive_until("ready")
    worker.event("1")
    assert worker.receive_until("response")[1] == b"made in init_context|same loop: True|closed: False"
    worker.stop()


def test_exit_handlers_of_the_function_run_when_the_worker_stops(gateway, tmp_path):
    marker = tmp_path / "marker"
    for concurrency in (1, 2):  # the blocking and the asyncio way of serving
        worker = gateway("exit_hook:handler", concurrency=concurrency, EXIT_MARKER=str(marker))
        worker.receive_until("ready")
        assert worker.stop()[0] == 0
        assert marker.read_text() == "exit handler ran"
        marker.unlink()


@pytest.mark.parametrize("handler,concurrency", [("preloaded:handler", 1), ("preloaded:handler", 2), ("preloaded:async_handler", 1)])
def test_after_fork_runs_in_a_worker_that_was_not_forked(gateway, handler, concurrency):
    """A function is the same whether its workers are forked or not: what it
    sets up for each worker is set up, after init_context."""
    worker = gateway(handler, concurrency=concurrency)
    worker.receive_until("ready")
    worker.event("1")
    seen = json.loads(worker.receive_until("response")[1])
    assert (seen["init_context"], seen["after_fork"]) == (1, 1)
    assert seen["forked_in"] == seen["loaded_in"] == worker.process.pid
    assert worker.stop()[0] == 0


@pytest.mark.parametrize("handler,concurrency", [("preloaded:handler", 1), ("preloaded:async_handler", 1)])
def test_a_failing_after_fork_is_fatal(gateway, handler, concurrency):
    worker = gateway(handler, concurrency=concurrency, PRELOAD_AFTER_FORK_FAILS="1")
    header, _ = worker.receive_until("fatal")
    assert "the worker could not be set up" in header["message"]
    assert worker.process.wait(timeout=20) == 2
