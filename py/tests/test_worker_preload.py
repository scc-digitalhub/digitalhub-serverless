# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Runs the worker with --preload: one process that loads the function, and a
worker forked from it for each connection of the gateway."""

import json
import os
import signal
import subprocess
import sys
import time

import pytest

from conftest import HANDLERS, PACKAGE_ROOT
from test_worker_listen import Listening


@pytest.fixture
def preloading():
    started = []

    def start(handler, concurrency=1, **environment):
        instance = Listening(handler, concurrency=concurrency, arguments=["--preload"], **environment)
        started.append(instance)
        return instance

    yield start
    for instance in started:
        instance.end()


def seen_by(connection, event_id="1"):
    header, body = connection.answer(event_id)
    assert header["t"] == "response", header
    return json.loads(body)


@pytest.mark.parametrize("handler,concurrency", [("preloaded:handler", 1), ("preloaded:handler", 3), ("preloaded:async_handler", 1)])
def test_each_connection_gets_a_worker_forked_from_the_loaded_function(preloading, tmp_path, handler, concurrency):
    marker = tmp_path / "inits"
    holder = preloading(handler, concurrency=concurrency, PRELOAD_MARKER=str(marker))
    first = holder.connect()
    # the first gateway connection sees the function being loaded
    assert first.until_ready() == ["importing", "init_context"]
    others = [holder.connect() for _ in range(3)]
    for other in others:
        assert other.until_ready() == []
    workers = [seen_by(connection) for connection in [first] + others]
    # four processes, none of them the one that loaded the function, which is their parent
    assert len({worker["pid"] for worker in workers}) == 4
    for worker in workers:
        assert worker["loaded_in"] == holder.process.pid == worker["parent"]
        assert worker["pid"] != holder.process.pid and worker["forked_in"] == worker["pid"]
        assert worker["init_context"] == 1 and worker["after_fork"] == 1
    assert marker.read_text().count("init_context in") == 1


def test_a_worker_takes_the_number_its_gateway_gives_it(preloading):
    holder = preloading("preloaded:handler")
    ids = []
    for number in (0, 1, 2):
        connection = holder.connect(hello=False)
        connection.send({"t": "hello", "v": 1, "worker_id": number})
        connection.until_ready()
        ids.append(seen_by(connection)["worker_id"])
    assert ids == ["0", "1", "2"]


def test_connections_that_come_while_the_function_loads_are_all_served(preloading):
    holder = preloading("slow_init:plain", SLOW_INIT_SECONDS="0.8")
    connections = [holder.connect() for _ in range(8)]  # all before the function is loaded
    for index, connection in enumerate(connections):
        connection.until_ready()
        assert connection.answer(str(index))[1] == b"initialised 1 times"


def test_a_worker_ends_with_its_connection_and_leaves_no_zombie(preloading):
    holder = preloading("preloaded:handler")
    connection = holder.connect()
    connection.until_ready()
    pid = seen_by(connection)["pid"]
    connection.close()
    deadline = time.time() + 10
    while time.time() < deadline:
        state = subprocess.run(["ps", "-o", "stat=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        if state == "":
            break  # gone, and reaped by the process it was forked from
        time.sleep(0.05)
    assert state == "", "the worker is still there, in state %r" % state
    # the process that holds the function is there for the next worker
    again = holder.connect()
    assert again.until_ready() == []
    assert seen_by(again)["pid"] != pid


def test_a_worker_that_dies_is_reported_by_the_process_it_came_from(preloading):
    holder = preloading("preloaded:handler")
    connection = holder.connect()
    connection.until_ready()
    connection.event("1", "/exit")
    with pytest.raises(EOFError):
        connection.receive()
    time.sleep(1.5)  # it asks after its workers once a second
    holder.process.send_signal(signal.SIGTERM)
    output = holder.process.communicate(timeout=20)[0].decode()
    assert "exited with status 7" in output


@pytest.mark.parametrize("handler,environment,expected", [
    ("preloaded:handler", {"PRELOAD_FAILS": "1"}, "the model could not be loaded"),
    ("preloaded_async_init:handler", {}, "with preload, init_context runs before the workers are forked"),
    ("preloaded:missing", {}, "missing"),
])
def test_a_function_that_cannot_be_loaded_is_fatal(preloading, handler, environment, expected):
    holder = preloading(handler, **environment)
    connection = holder.connect()
    while True:
        header, _ = connection.receive()
        if header["t"] == "fatal":
            break
    assert expected in header["message"]
    assert holder.process.wait(timeout=20) == 2


def test_a_worker_that_cannot_be_set_up_is_fatal_for_that_worker(preloading):
    holder = preloading("preloaded:handler", PRELOAD_AFTER_FORK_FAILS="1")
    connection = holder.connect()
    while True:
        header, _ = connection.receive()
        if header["t"] == "fatal":
            break
    assert "the worker could not be set up" in header["message"]
    # the function itself is loaded: the process that holds it stays
    time.sleep(0.2)
    assert holder.process.poll() is None


def test_threads_that_init_context_leaves_are_said(preloading):
    holder = preloading("preloaded:handler", PRELOAD_THREAD="1")
    connection = holder.connect()
    connection.until_ready()
    seen_by(connection)
    connection.close()  # the worker ends, and with it the last writer of the output
    time.sleep(0.3)
    holder.process.send_signal(signal.SIGTERM)
    output = holder.process.communicate(timeout=20)[0].decode()
    assert "init_context left 1 thread(s) running" in output


def test_preload_needs_an_address_to_listen_on():
    result = subprocess.run(
        [sys.executable, "-m", "dhserverless.worker", "--handler", "sample:handler", "--preload"],
        env=dict(os.environ, PYTHONPATH=os.pathsep.join([PACKAGE_ROOT, HANDLERS])), capture_output=True, timeout=30,
    )
    assert result.returncode == 2 and b"--preload needs --listen" in result.stderr


def test_workers_that_end_badly_while_the_process_logs_do_not_stop_it(preloading):
    """Workers ending and the process logging at the same moment: it once
    logged the first from a signal handler, inside the second, and waited
    for its own lock."""
    holder = Listening("preloaded:handler", arguments=["--preload", "--hello-timeout", "0.05"])
    try:
        first = holder.connect()
        first.until_ready()
        first.close()
        for _ in range(40):
            # a worker that is forked for a gateway that has left, and ends
            leaving = holder.connect()
            leaving.close()
            # a peer that says nothing, which the process logs
            silent = holder.connect(hello=False)
            time.sleep(0.06)
            silent.close()
        last = holder.connect()
        last.socket.settimeout(10)
        last.until_ready()
        assert seen_by(last)["after_fork"] == 1
    finally:
        holder.end()
