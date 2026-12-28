# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Runs the worker as one that the gateway does not start: it listens, and the
test connects to it as a gateway does, one connection after another."""

import json
import os
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time

import pytest

from conftest import HANDLERS, PACKAGE_ROOT
from dhserverless import protocol


class Connection(object):
    """One connection of a gateway to a worker that listens."""

    def __init__(self, family, address, hello=True):
        deadline = time.time() + 20
        while True:
            self.socket = socket.socket(family, socket.SOCK_STREAM)
            try:
                self.socket.connect(address)
                break
            except OSError:
                self.socket.close()
                if time.time() > deadline:
                    raise
                time.sleep(0.02)
        self.socket.settimeout(20)
        if hello:
            self.send({"t": "hello", "v": 1, "worker_id": 0})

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

    def until_ready(self):
        """Return the stages the worker reported before it was ready."""
        stages = []
        while True:
            header, _ = self.receive()
            if header["t"] == "ready":
                return stages
            assert header["t"] == "status", header
            stages.append(header["stage"])

    def event(self, event_id, path="/", body=b"", **extra):
        header = {"t": "event", "id": event_id, "kind": "http", "name": "http", "method": "GET", "path": path,
                  "url": path, "headers": {}, "fields": {}, "content_type": "", "ts": 1767225600000, "has_body": bool(body)}
        header.update(extra)
        self.send(header, body)

    def answer(self, event_id, path="/", **extra):
        self.event(event_id, path, **extra)
        while True:
            header, body = self.receive()
            if header.get("id") == event_id:
                return header, body

    def close(self):
        self.socket.close()


class Listening(object):
    """A worker process that listens on a Unix socket, or on a TCP port."""

    def __init__(self, handler, concurrency=1, tcp=False, **environment_changes):
        # a short path: the address of a Unix socket has about a hundred bytes
        self.directory = tempfile.mkdtemp(prefix="dhw", dir="/tmp")
        self.path = os.path.join(self.directory, "worker.sock")
        if tcp:
            probe = socket.socket()
            probe.bind(("127.0.0.1", 0))
            self.target = (socket.AF_INET, ("127.0.0.1", probe.getsockname()[1]))
            probe.close()
            address = "tcp://127.0.0.1:%d" % self.target[1][1]
        else:
            self.target = (socket.AF_UNIX, self.path)
            address = "unix://" + self.path
        environment = dict(os.environ, PYTHONPATH=os.pathsep.join([PACKAGE_ROOT, HANDLERS]))
        environment.update(environment_changes)
        self.process = subprocess.Popen(
            [sys.executable, "-u", "-m", "dhserverless.worker", "--handler", handler, "--listen", address,
             "--concurrency", str(concurrency)],
            env=environment, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        )

    def connect(self, **options):
        return Connection(*self.target, **options)

    def end(self):
        if self.process.poll() is None:
            self.process.kill()
        self.process.communicate()
        shutil.rmtree(self.directory, ignore_errors=True)


@pytest.fixture
def listening():
    started = []

    def start(handler, **options):
        instance = Listening(handler, **options)
        started.append(instance)
        return instance

    yield start
    for instance in started:
        instance.end()


@pytest.mark.parametrize("handler,concurrency", [("sample:handler", 1), ("sample:handler", 2), ("sample:async_handler", 1)])
def test_serves_one_gateway_after_another(listening, handler, concurrency):
    worker = listening(handler, concurrency=concurrency)
    first = worker.connect()
    # the first gateway sees the handler being loaded
    assert first.until_ready() == ["importing", "init_context"]
    assert first.answer("1")[0]["t"] == "response"
    first.close()
    # the next one finds it loaded: init_context does not run again
    for attempt in ("2", "3"):
        again = worker.connect()
        assert again.until_ready() == []
        header, body = again.answer(attempt, "/again")
        assert header["t"] == "response" and header["id"] == attempt
        again.close()
    assert worker.process.poll() is None


def test_listens_on_a_tcp_address(listening):
    worker = listening("sample:handler", tcp=True)
    gateway = worker.connect()
    gateway.until_ready()
    header, body = gateway.answer("1")
    assert header["status"] == 200 and json.loads(body)["greeting"] == "hello"


def test_an_async_function_keeps_its_loop_through_the_connections(listening):
    worker = listening("async_loop:handler")
    for attempt in range(3):
        gateway = worker.connect()
        gateway.until_ready()
        assert gateway.answer(str(attempt))[1] == b"made in init_context|same loop: True|closed: False"
        gateway.close()


def test_what_connects_and_is_not_a_gateway_does_not_stop_the_worker(listening):
    worker = listening("sample:handler")
    stranger = worker.connect(hello=False)
    stranger.socket.sendall(b"GET / HTTP/1.1\r\nHost: worker\r\n\r\n")
    stranger.close()
    silent = worker.connect(hello=False)
    silent.close()
    wrong = worker.connect(hello=False)
    wrong.send({"t": "hello", "v": 99})
    assert wrong.receive()[0]["t"] == "fatal"
    wrong.close()
    gateway = worker.connect()
    gateway.until_ready()
    assert gateway.answer("1")[0]["t"] == "response"


def test_an_event_of_a_connection_that_ended_is_not_answered_on_the_next(listening):
    worker = listening("sample:async_handler", concurrency=4)
    first = worker.connect()
    first.until_ready()
    first.event("same-id", fields={"sleep": 0.5})
    first.close()
    second = worker.connect()
    second.until_ready()
    # the same id, as a gateway that restarted may use: its answer, not the old one
    header, body = second.answer("same-id", "/new")
    assert body == b"async /new"
    time.sleep(0.7)
    header, body = second.answer("after", "/after")
    assert header["id"] == "after" and body == b"async /after"


def test_a_signal_stops_an_idle_worker_at_once(listening):
    for connected in (False, True):
        worker = listening("sample:handler")
        gateway = worker.connect()
        gateway.until_ready()
        if not connected:
            gateway.close()
            time.sleep(0.2)
        worker.process.send_signal(signal.SIGTERM)
        assert worker.process.wait(timeout=20) == 0
        # nothing is left where it listened
        assert not os.path.exists(worker.path)


@pytest.mark.parametrize("handler,concurrency,path,fields", [
    ("sample:handler", 1, "/sleep", {"seconds": 0.5}),
    ("sample:async_handler", 2, "/slow", {"sleep": 0.5}),
])
def test_a_signal_lets_the_event_in_flight_finish(listening, handler, concurrency, path, fields):
    worker = listening(handler, concurrency=concurrency)
    gateway = worker.connect()
    gateway.until_ready()
    gateway.event("1", path, fields=fields)
    time.sleep(0.2)
    worker.process.send_signal(signal.SIGTERM)
    header, _ = gateway.receive()
    assert header["t"] == "response" and header["id"] == "1"
    assert worker.process.wait(timeout=20) == 0


def test_a_stop_frame_ends_the_worker(listening):
    worker = listening("sample:handler")
    gateway = worker.connect()
    gateway.until_ready()
    gateway.send({"t": "stop", "deadline_ms": 1000})
    assert worker.process.wait(timeout=20) == 0


def test_failed_initialisation_is_fatal_and_ends_the_worker(listening):
    worker = listening("broken_init:handler")
    gateway = worker.connect()
    while True:
        header, _ = gateway.receive()
        if header["t"] == "fatal":
            break
    assert "init failed" in header["message"]
    assert worker.process.wait(timeout=20) == 2


def test_an_address_that_cannot_be_listened_on_is_said(listening):
    environment = dict(os.environ, PYTHONPATH=os.pathsep.join([PACKAGE_ROOT, HANDLERS]))
    for address in ("worker.sock", "unix://relative/worker.sock", "tcp://nowhere", "tcp://127.0.0.1:notaport"):
        result = subprocess.run(
            [sys.executable, "-m", "dhserverless.worker", "--handler", "sample:handler", "--listen", address],
            env=environment, capture_output=True, timeout=30,
        )
        assert result.returncode == 1 and b"cannot listen on" in result.stderr, (address, result)


@pytest.mark.parametrize("concurrency", [1, 2])
def test_a_malformed_frame_costs_the_connection_and_not_the_worker(listening, concurrency):
    worker = listening("sample:handler", concurrency=concurrency)
    gateway = worker.connect()
    gateway.until_ready()
    gateway.socket.sendall(struct.pack(">II", 9, 0) + b"not json!")
    # the worker closes its end: the read ends, and does not wait
    gateway.socket.settimeout(5)
    with pytest.raises(EOFError):
        gateway.receive()
    again = worker.connect()
    again.until_ready()
    assert again.answer("1")[0]["t"] == "response"
