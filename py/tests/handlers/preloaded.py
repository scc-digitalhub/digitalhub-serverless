# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""A function for workers that are forked from a process that has loaded it:
it says where init_context ran, where after_fork ran, and where it runs."""

import asyncio
import os
import threading

counts = {"init_context": 0, "after_fork": 0}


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
    if os.environ.get("PRELOAD_FAILS"):
        raise RuntimeError("the model could not be loaded")


def after_fork(context):
    counts["after_fork"] += 1
    context.forked_in = os.getpid()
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
    }


def handler(context, event):
    if event.path == "/exit":
        os._exit(7)
    return _seen(context)


async def async_handler(context, event):
    await asyncio.sleep(0)
    return _seen(context)
