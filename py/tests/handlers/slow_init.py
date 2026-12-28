# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Functions whose init_context takes a while, as one that loads a model does,
and that say how often it ran."""

import asyncio
import os
import time

runs = {"count": 0}


def init_context(context):
    runs["count"] += 1
    time.sleep(float(os.environ.get("SLOW_INIT_SECONDS", "0.5")))


def plain(context, event):
    return "initialised %d times" % runs["count"]


async def handler(context, event):
    await asyncio.sleep(0)
    return "initialised %d times" % runs["count"]
