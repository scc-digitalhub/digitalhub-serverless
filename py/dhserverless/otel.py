# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Optional link to OpenTelemetry: when the function's environment has the
opentelemetry API, the spans the function creates become children of the
gateway's span. Without it this module does nothing."""

try:
    from opentelemetry import context as _context
    from opentelemetry.propagate import extract as _extract
except ImportError:  # the usual case: nothing to install for the worker
    _context = None


def attach(traceparent):
    """Make the gateway's span the current one. Returns a token for detach."""
    if _context is None or not traceparent:
        return None
    return _context.attach(_extract({"traceparent": traceparent}))


def detach(token):
    if token is not None:
        _context.detach(token)
