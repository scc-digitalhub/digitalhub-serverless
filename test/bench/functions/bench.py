# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handlers used by the benchmarks. They import nothing from the serving
implementation, so the same file runs under every target."""


def echo(context, event):
    """Return the request body unchanged, as bytes."""
    return context.Response(
        body=event.body,
        headers={},
        content_type="application/octet-stream",
        status_code=200,
    )


def json_echo(context, event):
    """Receive a decoded JSON body and return it inside a JSON object."""
    return {"received": event.body}


def noop(context, event):
    return "ok"
