# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handlers used by the tests of the worker and of the job."""

import asyncio
import os
import time


def init_context(context):
    context.greeting = "hello"


def handler(context, event):
    if event.path == "/raise":
        raise ValueError("boom")
    if event.path == "/stream":
        return (part for part in ["one,", "two"])
    if event.path == "/slow":
        time.sleep(0.2)
        return "slow"
    if event.path == "/sleep":
        time.sleep(float(event.fields.get("seconds", 1)))
        return "slept"
    if event.path == "/big":
        return "x" * int(event.fields.get("n", 0))
    if event.path == "/log":
        context.logger.info_with("handling", path=event.path)
        return "logged"
    return {
        "greeting": context.greeting,
        "worker_id": context.worker_id,
        "method": event.method,
        "body_type": type(event.body).__name__,
        "trigger": event.trigger.kind,
    }


async def async_handler(context, event):
    await asyncio.sleep(float(event.fields.get("sleep", 0)))
    return "async " + event.path


async def async_blocking(context, event):
    """An async handler that blocks its loop, as code that was not written for
    one does: while it runs the worker reads nothing."""
    time.sleep(float(event.fields.get("seconds", 0)))
    return "blocked " + event.path


async def async_stream(context, event):
    async def items():
        yield b"a"
        yield {"b": 1}

    return context.Response(body=items(), content_type="application/x-ndjson", status_code=201)


def job_ok(context, event):
    with open(os.environ["JOB_OUTPUT"], "wb") as output:
        output.write(event.body if event.body is not None else b"<none>")
    return "done"


def job_fails(context, event):
    raise RuntimeError("job failed")


def job_bad_status(context, event):
    return context.Response(body="no", status_code=500)


def job_created(context, event):
    return 201, "created"


async def job_async_finally(context, event):
    """Waits; when the job is stopped, its finally block has to await."""
    try:
        with open(os.environ["JOB_OUTPUT"], "w") as output:
            output.write("started")
        await asyncio.sleep(30)
    finally:
        await asyncio.sleep(0.1)
        with open(os.environ["JOB_OUTPUT"], "w") as output:
            output.write("async finally ran")


async def job_leaves_a_task(context, event):
    """Returns while a task it started is still waiting."""

    async def background():
        try:
            await asyncio.sleep(30)
        finally:
            await asyncio.sleep(0.05)
            with open(os.environ["JOB_OUTPUT"], "w") as output:
                output.write("background task unwound")

    context.background = asyncio.ensure_future(background())
    await asyncio.sleep(0.05)
    return "done"


def job_finally(context, event):
    try:
        with open(os.environ["JOB_OUTPUT"], "w") as output:
            output.write("started")
        time.sleep(30)
    finally:
        with open(os.environ["JOB_OUTPUT"], "w") as output:
            output.write("finally ran")
