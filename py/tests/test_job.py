# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Runs jobs as the gateway does: one process, judged by its exit status."""

import os
import signal
import subprocess
import sys
import time

from conftest import HANDLERS, PACKAGE_ROOT


def run_job(handler, tmp_path, **environment):
    env = dict(os.environ, PYTHONPATH=os.pathsep.join([PACKAGE_ROOT, HANDLERS]), JOB_OUTPUT=str(tmp_path / "output"))
    env.update(environment)
    return subprocess.Popen([sys.executable, "-u", "-m", "dhserverless.job", "--handler", handler], env=env,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT)


def test_success(tmp_path):
    job = run_job("sample:job_ok", tmp_path)
    assert job.wait(timeout=30) == 0
    assert (tmp_path / "output").read_bytes() == b""


def test_input_file_becomes_the_event_body(tmp_path):
    (tmp_path / "input").write_bytes(b'{"text": "in"}')
    job = run_job("sample:job_ok", tmp_path, DH_JOB_INPUT=str(tmp_path / "input"))
    assert job.wait(timeout=30) == 0
    assert (tmp_path / "output").read_bytes() == b'{"text": "in"}'


def test_exception_fails_the_job(tmp_path):
    job = run_job("sample:job_fails", tmp_path)
    assert job.wait(timeout=30) == 1
    assert b"job failed" in job.stdout.read()


def test_status_outside_2xx_fails_the_job(tmp_path):
    assert run_job("sample:job_bad_status", tmp_path).wait(timeout=30) == 1
    assert run_job("sample:job_created", tmp_path).wait(timeout=30) == 0


def test_failed_initialisation(tmp_path):
    assert run_job("broken_init:handler", tmp_path).wait(timeout=30) == 2
    assert run_job("no_such_module:handler", tmp_path).wait(timeout=30) == 2


def test_async_handler(tmp_path):
    assert run_job("sample:async_handler", tmp_path).wait(timeout=30) == 0


def test_sigterm_runs_finally_blocks(tmp_path):
    job = run_job("sample:job_finally", tmp_path)
    deadline = time.time() + 20
    while not (tmp_path / "output").exists() and time.time() < deadline:
        time.sleep(0.05)
    job.send_signal(signal.SIGTERM)
    assert job.wait(timeout=30) == 128 + signal.SIGTERM
    assert (tmp_path / "output").read_text() == "finally ran"


def test_an_async_job_runs_init_context_and_the_handler_on_one_loop(tmp_path):
    job = run_job("async_loop:handler", tmp_path)
    assert job.wait(timeout=30) == 0, job.stdout.read().decode()
    assert (tmp_path / "output").read_text() == "made in init_context|same loop: True|closed: False"


def test_a_job_runs_an_async_stream_to_its_end(tmp_path):
    job = run_job("async_loop:stream", tmp_path)
    assert job.wait(timeout=30) == 0, job.stdout.read().decode()
    assert (tmp_path / "output").read_text() == "stream ran to the end"


def test_sigterm_lets_an_async_finally_block_await(tmp_path):
    job = run_job("sample:job_async_finally", tmp_path)
    deadline = time.time() + 20
    while not (tmp_path / "output").exists() and time.time() < deadline:
        time.sleep(0.05)
    time.sleep(0.2)  # the handler is waiting in its sleep
    job.send_signal(signal.SIGTERM)
    assert job.wait(timeout=30) == 128 + signal.SIGTERM
    output = job.stdout.read().decode()
    assert (tmp_path / "output").read_text() == "async finally ran", output
    assert "no running event loop" not in output


def test_tasks_left_running_are_unwound_at_the_end(tmp_path):
    job = run_job("sample:job_leaves_a_task", tmp_path)
    assert job.wait(timeout=30) == 0, job.stdout.read().decode()
    assert (tmp_path / "output").read_text() == "background task unwound"


def test_a_job_runs_what_the_function_sets_up_for_each_worker(tmp_path):
    job = run_job("preloaded:job", tmp_path)
    assert job.wait(timeout=30) == 0
    assert (tmp_path / "output").read_text() == "1 1 %d %d" % (job.pid, job.pid)
    assert run_job("preloaded:job", tmp_path, PRELOAD_AFTER_FORK_FAILS="1").wait(timeout=30) == 2
