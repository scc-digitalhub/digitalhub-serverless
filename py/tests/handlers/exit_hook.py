# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""A function that registers something to run when its process ends."""

import atexit
import os


def _flush():
    with open(os.environ["EXIT_MARKER"], "w") as output:
        output.write("exit handler ran")


def init_context(context):
    atexit.register(_flush)


def handler(context, event):
    return "ok"
