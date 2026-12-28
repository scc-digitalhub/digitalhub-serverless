# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""A function that holds a model, for the end-to-end test of preload."""

import os

runs = {"init_context": 0}


def init_context(context):
    runs["init_context"] += 1
    context.model = bytearray(8 << 20)
    context.loaded_in = os.getpid()
    with open(os.environ["E2E_PRELOAD_MARKER"], "a") as output:
        output.write("loaded in %d\n" % os.getpid())


def after_fork(context):
    context.forked_in = os.getpid()


def handler(context, event):
    if event.path == "/exit":
        os._exit(9)
    return {
        "pid": os.getpid(),
        "worker_id": context.worker_id,
        "loaded_in": context.loaded_in,
        "forked_in": getattr(context, "forked_in", None),
        "model_bytes": len(context.model),
    }
