# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Job whose init_context fails: the handler must not run."""

import os


def init_context(context):
    raise RuntimeError("init failed")


def handler(context, event):
    with open(os.environ["JOB_OUTPUT_FILE"], "w") as output:
        output.write("handler ran")
