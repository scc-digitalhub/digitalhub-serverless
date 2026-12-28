# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""A function for workers that are forked from a process that has loaded it:
it says where init_context ran, where after_fork ran, and where it runs."""

import asyncio
import atexit
import multiprocessing
import os
import resource
import subprocess
import tempfile
import threading
import time

counts = {"init_context": 0, "after_fork": 0, "forks": 0}
_fork = os.fork


def _note(text):
    with open(os.environ["PRELOAD_EXIT_MARKER"], "a") as output:
        output.write("%s in %d\n" % (text, os.getpid()))


def _slow_exit(seconds):
    time.sleep(seconds)
    _note("an exit handler that takes %s s finished" % seconds)


def _daemon():
    """A process as multiprocessing makes it by default on Linux, ended with
    the process that started it."""
    process = multiprocessing.get_context("fork").Process(target=time.sleep, args=(60,), daemon=True)
    process.start()
    return process


def _terminated():
    """Start a process and end it, as its terminate() does: with SIGTERM."""
    process = multiprocessing.get_context("fork").Process(target=time.sleep, args=(60,))
    process.start()
    time.sleep(0.1)
    process.terminate()
    process.join(2)
    ended = not process.is_alive()
    if not ended:
        process.kill()
        process.join()
    return {"ended": ended, "exitcode": process.exitcode, "pid": os.getpid()}


def _failing_fork():
    counts["forks"] += 1
    if counts["forks"] == int(os.environ["PRELOAD_FORK_FAILS_AT"]):
        raise BlockingIOError(11, "Resource temporarily unavailable")
    return _fork()


def init_context(context):
    counts["init_context"] += 1
    context.loaded_in = os.getpid()
    context.model = bytearray(int(os.environ.get("PRELOAD_MODEL_BYTES", "1048576")))
    marker = os.environ.get("PRELOAD_MARKER")
    if marker:
        with open(marker, "a") as output:
            output.write("init_context in %d\n" % os.getpid())
    if os.environ.get("PRELOAD_THREAD"):
        threading.Thread(target=threading.Event().wait, daemon=True).start()
    if os.environ.get("PRELOAD_EXIT_MARKER"):
        atexit.register(_note, "what init_context registered ran")
    if os.environ.get("PRELOAD_CHILD"):
        # a process of the function's own: how it ended is the function's to ask
        child = subprocess.Popen(["sh", "-c", "exit 5"])
        atexit.register(lambda: _note("the child of init_context ended with %s" % child.wait()))
    if os.environ.get("PRELOAD_FORK_FAILS_AT"):
        os.fork = _failing_fork
    if os.environ.get("PRELOAD_TEMP"):
        context.shared_directory = tempfile.TemporaryDirectory()
    if os.environ.get("PRELOAD_DAEMON"):
        context.shared_daemon = _daemon()
    if os.environ.get("PRELOAD_OPEN_FILES"):
        # as a function that keeps many files open: what is opened after
        # them has a number that select() does not take
        count = int(os.environ["PRELOAD_OPEN_FILES"])
        soft, hard = resource.getrlimit(resource.RLIMIT_NOFILE)
        if soft < count + 200:
            resource.setrlimit(resource.RLIMIT_NOFILE, (count + 200, hard))
        context.files = [open(os.devnull) for _ in range(count)]
    if os.environ.get("PRELOAD_FAILS"):
        raise RuntimeError("the model could not be loaded")


def after_fork(context):
    counts["after_fork"] += 1
    context.forked_in = os.getpid()
    if os.environ.get("PRELOAD_EXIT_MARKER"):
        atexit.register(_note, "what after_fork registered ran")
    if os.environ.get("PRELOAD_SLOW_EXIT"):
        atexit.register(_slow_exit, float(os.environ["PRELOAD_SLOW_EXIT"]))
    if os.environ.get("PRELOAD_TEMP"):
        context.own_directory = tempfile.TemporaryDirectory()
    if os.environ.get("PRELOAD_DAEMON"):
        context.own_daemon = _daemon()
    if os.environ.get("PRELOAD_AFTER_FORK_FAILS"):
        raise RuntimeError("the worker could not be set up")


def _seen(context):
    return {
        "pid": os.getpid(),
        "parent": os.getppid(),
        "worker_id": context.worker_id,
        "loaded_in": context.loaded_in,
        "forked_in": getattr(context, "forked_in", None),
        "init_context": counts["init_context"],
        "after_fork": counts["after_fork"],
        "model_bytes": len(context.model),
        "directories": [getattr(getattr(context, name, None), "name", None) for name in ("shared_directory", "own_directory")],
        "daemons": [getattr(getattr(context, name, None), "pid", None) for name in ("shared_daemon", "own_daemon")],
    }


def _child():
    """Start a process that outlives a call, and the worker: it has what the
    worker has open, its connection to the gateway for one."""
    pid = _fork()
    if pid == 0:
        try:
            time.sleep(60)
        finally:
            os._exit(0)
    return pid


def handler(context, event):
    if event.path == "/exit":
        os._exit(7)
    if event.path == "/leave-child":
        _child()
        os._exit(3)
    if event.path == "/child":
        return dict(_seen(context), child=_child())
    if event.path == "/wait-for-child":
        child = subprocess.Popen(["sleep", "60"])
        with open(os.environ["PRELOAD_CHILDREN"], "w") as output:
            output.write("%d\n" % child.pid)
        child.wait()
    if event.path == "/slow":
        time.sleep(0.6)
    if event.path == "/terminate":
        return _terminated()
    return _seen(context)


async def async_handler(context, event):
    await asyncio.sleep(0.6 if event.path == "/slow" else 0)
    if event.path == "/terminate":
        result = _terminated()
        await asyncio.sleep(0.2)  # the loop takes what a signal left for it, if any did
        return result
    return _seen(context)


def job(context, event):
    with open(os.environ["JOB_OUTPUT"], "w") as output:
        output.write("%(init_context)d %(after_fork)d %(forked_in)s %(pid)s" % _seen(context))
