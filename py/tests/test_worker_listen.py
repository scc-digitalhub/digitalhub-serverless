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

    def __init__(self, handler, concurrency=1, tcp=False, arguments=(), path=None, pass_fds=(), **environment_changes):
        # a short path: the address of a Unix socket has about a hundred bytes
        self.directory = tempfile.mkdtemp(prefix="dhw", dir="/tmp")
        self.path = path or os.path.join(self.directory, "worker.sock")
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
             "--concurrency", str(concurrency)] + list(arguments),
            env=environment, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, pass_fds=pass_fds,
            # a session of its own: what it leaves behind is found by it, the
            # workers that a preloading process forks included
            start_new_session=True,
        )
        self.address = address

    def connect(self, **options):
        return Connection(*self.target, **options)

    def end(self):
        # its session: the workers that a preloading process forks are in it,
        # each with a process group of its own
        for pid in subprocess.run(["ps", "-A", "-o", "pid="], capture_output=True, text=True).stdout.split():
            try:
                if os.getsid(int(pid)) == self.process.pid:
                    os.kill(int(pid), signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass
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


@pytest.mark.parametrize("handler,concurrency,tcp", [
    ("slow_init:plain", 1, False),
    ("slow_init:handler", 1, False),
    ("slow_init:handler", 1, True),
    ("slow_init:plain", 2, False),
    ("slow_init:plain", 2, True),
])
def test_a_gateway_that_leaves_while_the_function_loads_does_not_end_the_worker(listening, handler, concurrency, tcp):
    worker = listening(handler, concurrency=concurrency, tcp=tcp, SLOW_INIT_SECONDS="0.6")
    first = worker.connect()
    while True:
        header, _ = first.receive()
        if header["t"] == "status" and header["stage"] == "init_context":
            break
    # its time to wait is over: it leaves, without reading what was sent
    first.close()
    # the function goes on loading, and is there for the gateway that comes
    # next: loaded once
    second = worker.connect()
    second.until_ready()
    assert second.answer("1")[1] == b"initialised 1 times"
    second.close()
    third = worker.connect()
    assert third.until_ready() == []
    assert third.answer("2")[1] == b"initialised 1 times"
    assert worker.process.poll() is None


@pytest.mark.parametrize("concurrency", [1, 2])
def test_a_peer_that_says_nothing_does_not_keep_the_gateway_waiting(listening, concurrency):
    worker = listening("sample:handler", concurrency=concurrency, arguments=["--hello-timeout", "0.5"])
    # from the first connection on, and when the function is loaded
    for _ in range(2):
        silent = worker.connect(hello=False)
        began = time.time()
        gateway = worker.connect()
        gateway.until_ready()
        assert time.time() - began < 3
        assert gateway.answer("1")[0]["t"] == "response"
        gateway.close()
        # the silent one was shown the door
        silent.socket.settimeout(5)
        assert silent.socket.recv(1) == b""
        silent.close()


@pytest.mark.parametrize("concurrency", [1, 2])
def test_a_signal_stops_a_worker_that_waits_for_a_hello(listening, concurrency):
    # a long time for the hello: it is the signal that ends the wait
    worker = listening("sample:handler", concurrency=concurrency, arguments=["--hello-timeout", "60"])
    gateway = worker.connect()
    gateway.until_ready()
    gateway.close()
    silent = worker.connect(hello=False)
    time.sleep(0.3)
    worker.process.send_signal(signal.SIGTERM)
    assert worker.process.wait(timeout=5) == 0
    silent.close()


def test_a_first_frame_that_is_not_a_hello_costs_the_connection(listening):
    worker = listening("sample:handler")
    for concurrency_of_first in (False, True):
        early = worker.connect(hello=False)
        early.event("1")
        assert early.receive()[0]["t"] == "fatal"
        early.socket.settimeout(5)
        with pytest.raises(EOFError):
            early.receive()
        gateway = worker.connect()
        gateway.until_ready()
        assert gateway.answer("2")[0]["t"] == "response"
        gateway.close()


@pytest.mark.parametrize("concurrency", [1, 2])
def test_the_frame_limit_is_that_of_each_gateway(listening, concurrency):
    worker = listening("sample:handler", concurrency=concurrency)
    small = Connection(*worker.target, hello=False)
    small.send({"t": "hello", "v": 1, "worker_id": 0, "max_frame": (1 << 20) + 4096})
    small.until_ready()
    assert small.answer("big", "/big", fields={"n": 10000})[0]["t"] == "error"
    small.close()
    # a gateway that names no limit has the default one, not the last one
    default = worker.connect()
    default.until_ready()
    header, body = default.answer("big", "/big", fields={"n": 10000})
    assert header["t"] == "response" and len(body) == 10000


def test_a_file_that_is_not_a_socket_is_not_removed(listening, tmp_path):
    directory = tempfile.mkdtemp(prefix="dhw", dir="/tmp")
    precious = os.path.join(directory, "data")
    with open(precious, "w") as output:
        output.write("not a socket")
    worker = listening("sample:handler", path=precious)
    assert worker.process.wait(timeout=20) == 1
    assert b"is not a socket" in worker.process.stdout.read()
    with open(precious) as kept:
        assert kept.read() == "not a socket"
    shutil.rmtree(directory)


def test_a_worker_that_stops_leaves_the_socket_of_the_one_that_replaced_it(listening):
    old = listening("sample:handler")
    gateway = old.connect()
    gateway.until_ready()
    # the old one is still finishing an event when the new one starts there
    gateway.event("slow", "/sleep", fields={"seconds": 0.8})
    time.sleep(0.1)
    new = listening("sample:handler", path=old.path)
    deadline = time.time() + 10
    inode = os.stat(old.path).st_ino
    while os.stat(old.path).st_ino == inode and time.time() < deadline:
        time.sleep(0.02)
    old.process.send_signal(signal.SIGTERM)
    assert gateway.receive()[0]["t"] == "response"
    assert old.process.wait(timeout=20) == 0
    # the new one is still reached where it listens
    assert os.path.exists(old.path)
    again = new.connect()
    again.until_ready()
    assert again.answer("1")[0]["t"] == "response"


def test_the_socket_takes_the_mode_it_is_given(listening):
    worker = listening("sample:handler", arguments=["--socket-mode", "660"])
    gateway = worker.connect()
    gateway.until_ready()
    assert os.stat(worker.path).st_mode & 0o777 == 0o660


def test_listening_beyond_the_loopback_is_said(listening):
    probe = socket.socket()
    probe.bind(("127.0.0.1", 0))
    port = probe.getsockname()[1]
    probe.close()
    environment = dict(os.environ, PYTHONPATH=os.pathsep.join([PACKAGE_ROOT, HANDLERS]))
    process = subprocess.Popen(
        [sys.executable, "-u", "-m", "dhserverless.worker", "--handler", "sample:handler", "--listen", "tcp://0.0.0.0:%d" % port],
        env=environment, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
    )
    try:
        gateway = Connection(socket.AF_INET, ("127.0.0.1", port))
        gateway.until_ready()
        process.send_signal(signal.SIGTERM)
        output = process.communicate(timeout=20)[0].decode()
    finally:
        if process.poll() is None:
            process.kill()
    assert "not authenticated" in output and process.returncode == 0


def test_an_event_that_comes_with_the_signal_is_not_dropped():
    """The signal may fall between the wait for a frame and its reading: the
    event that is there is answered, and the worker stops after it."""
    from dhserverless import worker as worker_module

    if HANDLERS not in sys.path:
        sys.path.insert(0, HANDLERS)
    ours, theirs = socket.socketpair()
    ours.settimeout(20)
    served = worker_module.Worker("sample:handler", 0)
    served.init_context = served.load(lambda header: None)
    control = worker_module.Control()
    channel = worker_module.Channel(theirs)
    wait = channel.await_frame

    def interrupted():
        wait()  # the frame is there
        control.stopping = True
        raise worker_module.Stopped()

    channel.await_frame = interrupted
    header = {"t": "event", "id": "last", "kind": "http", "name": "http", "method": "GET", "path": "/", "url": "/",
              "headers": {}, "fields": {}, "content_type": "", "ts": 1767225600000, "has_body": False}
    ours.sendall(protocol.encode(header))
    assert worker_module.BlockingServer(served, channel, control).serve(served.init_context) == worker_module.EXIT_OK
    received = b""
    ours.settimeout(1)
    try:
        while True:
            piece = ours.recv(65536)
            if not piece:
                break
            received += piece
    except socket.timeout:
        pass
    assert b'"ready"' in received and b'"response"' in received and b'"last"' in received

    # with nothing there, the signal ends the wait
    control = worker_module.Control()
    channel = worker_module.Channel(theirs)

    def stopped():
        control.stopping = True
        raise worker_module.Stopped()

    channel.await_frame = stopped
    with pytest.raises(worker_module.Stopped):
        worker_module.BlockingServer(served, channel, control).serve(served.init_context)
    ours.close()
    theirs.close()


def test_a_signal_just_before_a_wait_ends_the_wait():
    """The worker says it is idle, and then looks whether it is to stop: a
    signal that was noted a moment before the wait is not slept through."""
    from dhserverless.worker import Control, Stopped

    control = Control()
    control.stop()  # noted: the worker was not idle
    assert control.stopping
    with pytest.raises(Stopped):
        with control:
            pytest.fail("the wait began")
    assert not control.idle
    # and one that falls during the wait ends it
    control = Control()
    with pytest.raises(Stopped):
        with control:
            control.stop()
    assert not control.idle


@pytest.mark.parametrize("handler", ["preloaded:handler", "preloaded:async_handler"])
def test_after_fork_runs_once_in_a_worker_that_listens(listening, handler):
    worker = listening(handler)
    for attempt in ("1", "2"):
        connection = worker.connect()
        connection.until_ready()
        seen = json.loads(connection.answer(attempt)[1])
        assert (seen["init_context"], seen["after_fork"]) == (1, 1)
        assert seen["forked_in"] == worker.process.pid
        connection.close()


@pytest.mark.parametrize("handler,concurrency", [("preloaded:handler", 1), ("preloaded:handler", 2), ("preloaded:async_handler", 1)])
def test_a_process_that_the_worker_forks_is_ended_by_a_signal_and_the_worker_is_not(listening, handler, concurrency):
    worker = listening(handler, concurrency=concurrency)
    connection = worker.connect()
    connection.until_ready()
    for attempt in ("1", "2"):
        header, body = connection.answer(attempt, "/terminate")
        assert header["t"] == "response", header
        result = json.loads(body)
        assert (result["ended"], result["exitcode"], result["pid"]) == (True, -signal.SIGTERM, worker.process.pid)
    assert connection.answer("3")[0]["t"] == "response"
    assert worker.process.poll() is None
