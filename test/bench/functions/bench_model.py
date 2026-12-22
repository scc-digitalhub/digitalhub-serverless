# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Service that holds a "model" in memory: BENCH_MODEL_MB megabytes allocated
and touched in init_context, so they count in the resident set size."""

import os

PAGE = 4096


def init_context(context):
    size = int(os.environ.get("BENCH_MODEL_MB", "500")) * 1024 * 1024
    model = bytearray(size)
    # touch every page: untouched zero pages are not resident
    for offset in range(0, size, PAGE):
        model[offset] = 1
    setattr(context, "model", model)


def handler(context, event):
    return str(len(context.model))
