# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Runs the worker with --preload: one process that loads the function, and a
worker forked from it for each connection of the gateway."""

import json
import os
import select
import signal
import socket
import struct
import subprocess
import sys
import time

import pytest

from conftest import HANDLERS, PACKAGE_ROOT
from test_worker_listen import Listening


@pytest.fixture
def preloading():
    started = []

    def start(handler, concurrency=1, report=False, **environment):
        arguments, descriptors = ["--preload"], ()
        if report:
            # as the gateway starts it: with a pipe to say of its workers on
            reports, theirs = os.pipe()
            arguments, descriptors = arguments + ["--report-fd", str(theirs)], (theirs,)
        instance = Listening(handler, concurrency=concurrency, arguments=arguments, pass_fds=descriptors, **environment)
        if report:
            os.close(theirs)
            instance.reports = reports
        started.append(instance)
        return instance

    yield start
    for instance in started:
        instance.end()
        if hasattr(instance, "reports"):
            os.close(instance.reports)


def said(holder, within=10):
    """The next thing the process says of its workers."""
    def read(count):
        data = b""
        while len(data) < count:
            assert select.select([holder.reports], [], [], within)[0], "nothing was said in %s seconds" % within
            chunk = os.read(holder.reports, count - len(data))
            assert chunk, "the process closed its reports"
            data += chunk
        return data

    header_length, body_length = struct.unpack(">II", read(8))
    assert body_length == 0
    return json.loads(read(header_length))


def linked(holder, link, worker_id=0):
    """A connection as the gateway makes it: with a name for the worker to
    be spoken of by."""
    connection = holder.connect(hello=False)
    connection.send({"t": "hello", "v": 1, "worker_id": worker_id, "link": link})
    return connection


def gone(pid):
    return subprocess.run(["ps", "-o", "stat=", "-p", str(pid)], capture_output=True, text=True).stdout.strip() == ""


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
    time.sleep(1.5)  # it asks after its workers once a second, when it is not told
    holder.process.send_signal(signal.SIGTERM)
    output = holder.process.communicate(timeout=20)[0].decode()
    assert "exited with status 7" in output


def test_the_process_says_which_workers_it_forked_and_how_each_ended(preloading):
    holder = preloading("preloaded:handler", report=True)
    first, second = linked(holder, "a"), linked(holder, "b", worker_id=1)
    first.until_ready(), second.until_ready()
    forked = [said(holder), said(holder)]
    assert [(report["t"], report["link"]) for report in forked] == [("forked", "a"), ("forked", "b")]
    assert [report["pid"] for report in forked] == [seen_by(first)["pid"], seen_by(second)["pid"]]

    first.event("2", "/exit")
    began = time.time()
    assert said(holder) == {"t": "exited", "link": "a", "pid": forked[0]["pid"], "status": 7}
    # told by the signal of the exit, not found at the next look, a second apart
    assert time.time() - began < 0.9

    os.kill(forked[1]["pid"], signal.SIGKILL)
    assert said(holder) == {"t": "exited", "link": "b", "pid": forked[1]["pid"], "signal": 9}


def test_a_worker_leads_a_process_group_of_its_own(preloading):
    holder = preloading("preloaded:handler", report=True)
    for link in ("a", "b"):
        connection = linked(holder, link)
        pid = said(holder)["pid"]
        # already when the gateway hears of the worker, before it is ready
        assert os.getpgid(pid) == pid != os.getpgid(holder.process.pid)
        connection.until_ready()


def test_a_worker_that_left_a_process_behind_is_said_to_be_gone(preloading):
    """The connection does not say it: what the worker started has it open."""
    holder = preloading("preloaded:handler", report=True)
    connection = linked(holder, "a")
    connection.until_ready()
    forked = said(holder)
    connection.event("1", "/leave-child")
    assert said(holder) == {"t": "exited", "link": "a", "pid": forked["pid"], "status": 3}
    connection.socket.settimeout(0.5)
    with pytest.raises(socket.timeout):
        connection.receive()  # not the end of the connection: nothing at all


def test_a_worker_that_cannot_be_forked_costs_no_other(preloading):
    holder = preloading("preloaded:handler", report=True, PRELOAD_FORK_FAILS_AT="2")
    first = linked(holder, "a")
    first.until_ready()
    assert said(holder)["t"] == "forked"
    refused = linked(holder, "b", worker_id=1)
    header, _ = refused.receive()
    assert header["t"] == "fatal" and "could not be forked: BlockingIOError" in header["message"]
    with pytest.raises(EOFError):
        refused.receive()
    assert said(holder) == {"t": "exited", "link": "b"}
    # the worker that runs goes on, the function stays loaded, and the next worker is made
    assert seen_by(first)["init_context"] == 1
    third = linked(holder, "c", worker_id=1)
    assert third.until_ready() == []
    assert said(holder)["link"] == "c"
    assert seen_by(third)["loaded_in"] == holder.process.pid == seen_by(first)["loaded_in"]


def test_a_worker_runs_at_its_exit_what_it_registered_and_not_what_the_process_did(preloading, tmp_path):
    marker = tmp_path / "exits"
    holder = preloading("preloaded:handler", report=True, PRELOAD_EXIT_MARKER=str(marker))
    workers = []
    for link in ("a", "b"):
        connection = linked(holder, link)
        connection.until_ready()
        workers.append(said(holder)["pid"])
        connection.send({"t": "stop"})
        assert said(holder) == {"t": "exited", "link": link, "pid": workers[-1], "status": 0}
    # each worker ran its own, and none what belongs to the process they share
    assert marker.read_text().splitlines() == ["what after_fork registered ran in %d" % pid for pid in workers]
    # the process runs its own when it is stopped
    holder.process.send_signal(signal.SIGTERM)
    assert holder.process.wait(timeout=20) == 0
    assert marker.read_text().splitlines()[2:] == ["what init_context registered ran in %d" % holder.process.pid]


def test_a_process_of_the_function_is_not_taken_for_a_worker(preloading, tmp_path):
    marker = tmp_path / "exits"
    holder = preloading("preloaded:handler", PRELOAD_CHILD="1", PRELOAD_EXIT_MARKER=str(marker))
    connection = holder.connect()
    connection.until_ready()
    seen_by(connection)
    connection.close()
    time.sleep(1.3)  # the workers were asked after, at least once
    holder.process.send_signal(signal.SIGTERM)
    output = holder.process.communicate(timeout=20)[0].decode()
    assert "exited with status 5" not in output
    # how it ended is still there for the function to ask
    assert "the child of init_context ended with 5 in %d" % holder.process.pid in marker.read_text()


@pytest.mark.parametrize("handler,concurrency", [("preloaded:handler", 1), ("preloaded:handler", 2), ("preloaded:async_handler", 1)])
def test_a_signal_stops_the_process_and_its_workers_after_what_they_have_in_flight(preloading, handler, concurrency):
    holder = preloading(handler, concurrency=concurrency)
    busy, idle = holder.connect(), holder.connect()
    busy.until_ready(), idle.until_ready()
    workers = [seen_by(busy)["pid"], seen_by(idle)["pid"]]
    busy.event("2", "/slow")
    time.sleep(0.2)
    holder.process.send_signal(signal.SIGTERM)
    # the event in flight is answered
    header, _ = busy.receive()
    assert (header["t"], header["id"], header["status"]) == ("response", "2", 200)
    assert holder.process.wait(timeout=20) == 0
    assert all(gone(pid) for pid in workers)
    assert not os.path.exists(holder.path)  # the socket is removed
    # nobody is made a worker any more
    with pytest.raises(OSError):
        socket.socket(socket.AF_UNIX).connect(holder.path)


@pytest.mark.parametrize("loads", [False, True])
def test_a_signal_stops_a_process_that_has_no_worker(preloading, loads):
    """As the main process of a container it would otherwise not be stopped
    by a signal at all: a signal without a handler is not delivered there."""
    holder = preloading("slow_init:plain", SLOW_INIT_SECONDS="30")
    # the socket is there, and with it what handles the signals
    connection = holder.connect(hello=loads)
    if loads:
        while connection.receive()[0] != {"t": "status", "stage": "init_context"}:
            pass
        time.sleep(0.2)  # init_context runs, for half a minute
    began = time.time()
    holder.process.send_signal(signal.SIGTERM)
    assert holder.process.wait(timeout=20) == 0
    assert time.time() - began < 5
    assert not os.path.exists(holder.path)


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


VARIANTS = [("preloaded:handler", 1), ("preloaded:handler", 2), ("preloaded:async_handler", 1)]


@pytest.mark.parametrize("handler,concurrency", VARIANTS)
def test_a_process_that_a_worker_forks_is_ended_by_a_signal_and_the_worker_is_not(preloading, handler, concurrency):
    """What a worker does with SIGTERM is not for a process it forks, as
    multiprocessing does: that one is ended by it. And the signal sent to it
    is not taken by the worker for its own."""
    holder = preloading(handler, concurrency=concurrency)
    connection = holder.connect()
    connection.until_ready()
    for attempt in ("1", "2"):
        header, body = connection.answer(attempt, "/terminate")
        assert header["t"] == "response", header
        result = json.loads(body)
        assert (result["ended"], result["exitcode"]) == (True, -signal.SIGTERM)
    # the worker goes on: the same one answers
    assert seen_by(connection, "3")["pid"] == result["pid"]


def test_a_worker_runs_at_its_exit_what_libraries_registered_once_for_the_process(preloading):
    """A temporary directory is removed, and a daemon of multiprocessing
    ended, by handlers their libraries register once. The worker has them,
    for what it made itself and not for what the process it came from made."""
    holder = preloading("preloaded:handler", report=True, PRELOAD_TEMP="1", PRELOAD_DAEMON="1")
    for link in ("a", "b"):
        connection = linked(holder, link)
        connection.until_ready()
        said(holder)
        seen = seen_by(connection)
        (shared, own), (shared_daemon, own_daemon) = seen["directories"], seen["daemons"]
        assert os.path.isdir(shared) and os.path.isdir(own) and not gone(shared_daemon) and not gone(own_daemon)
        connection.send({"t": "stop"})
        assert said(holder)["status"] == 0
        assert not os.path.exists(own) and gone(own_daemon)
        assert os.path.isdir(shared) and not gone(shared_daemon)
    holder.process.send_signal(signal.SIGTERM)
    assert holder.process.wait(timeout=20) == 0
    assert not os.path.exists(shared) and gone(shared_daemon)


def test_a_function_that_keeps_many_files_open(preloading):
    """The descriptors the process makes after init_context have numbers
    that select() refuses."""
    holder = preloading("preloaded:handler", PRELOAD_OPEN_FILES="1100")
    for _ in range(3):
        connection = holder.connect()
        connection.until_ready()
        assert seen_by(connection)["loaded_in"] == holder.process.pid
        connection.close()
        time.sleep(0.2)  # the worker ends, and the process is told
    assert holder.process.poll() is None
