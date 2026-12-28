# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handlers of the end-to-end tests of dhgateway."""

import os
import time


def init_context(context):
    delay = float(os.environ.get("E2E_INIT_SECONDS", "0"))
    if delay:
        time.sleep(delay)
    context.initialised = True


def handler(context, event):
    if event.path == "/env":
        return os.environ.get(event.fields.get("name", ""), "")
    if event.path == "/slow":
        time.sleep(float(event.fields.get("seconds", 1)))
        return "slow done"
    if event.path == "/debug":
        context.logger.debug_with("e2e debug line", marker=event.fields.get("marker", ""))
        return "logged"
    if event.path == "/log":
        context.logger.info_with("e2e log line", marker=event.fields.get("marker", ""))
        return "logged"
    if event.path == "/stream":
        def parts():
            for index in range(3):
                yield "part %d\n" % index
                time.sleep(0.05)
        return parts()
    if event.path == "/big":
        return context.Response(body=event.body, content_type="application/octet-stream")
    return "ok"


async def blocking(context, event):
    """An async handler that blocks its loop, as code that was not written for
    one does: while it runs, the worker reads nothing of what it is sent."""
    time.sleep(float(event.fields.get("seconds", 1)))
    return "blocked for a while"


def job_sleep(context, event):
    marker = os.environ.get("E2E_MARKER")
    try:
        if marker:
            with open(marker, "w") as output:
                output.write("started")
        time.sleep(60)
    finally:
        if marker:
            with open(marker, "w") as output:
                output.write("finally ran")


def job_env(context, event):
    with open(os.environ["E2E_MARKER"], "w") as output:
        output.write("%s|%s|%s" % (os.environ.get("E2E_PREPARED", ""), bool(os.environ.get("TRACEPARENT") is not None),
                                   event.body.decode()))
