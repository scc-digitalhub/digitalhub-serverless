# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Job handlers used by the behaviour tests.

Each handler writes what it saw to the file named by JOB_OUTPUT_FILE, so the
test knows that it ran and with which event.
"""

import json
import os


def init_context(context):
    setattr(context, "greeting", "set by init_context")


def _record(context, event, name):
    body = event.body
    if isinstance(body, (bytes, bytearray)):
        body = bytes(body).decode("latin-1")
    with open(os.environ["JOB_OUTPUT_FILE"], "w") as output:
        json.dump(
            {
                "handler": name,
                "greeting": getattr(context, "greeting", None),
                "trigger_kind": event.trigger.kind,
                "body_type": type(event.body).__name__,
                "body": body,
            },
            output,
            sort_keys=True,
        )


def ok(context, event):
    _record(context, event, "ok")
    return {"done": True}


def returns_none(context, event):
    _record(context, event, "returns_none")


def raises(context, event):
    _record(context, event, "raises")
    raise ValueError("boom")


def status_500(context, event):
    _record(context, event, "status_500")
    return context.Response(body="failed", headers={}, content_type="text/plain", status_code=500)


def status_201(context, event):
    _record(context, event, "status_201")
    return 201, "created"
