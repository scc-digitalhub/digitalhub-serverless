# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""An async function behind workers that are forked: what belongs to an
event loop is made in after_fork, on the loop of each worker."""

import asyncio
import os


def init_context(context):
    context.loaded_in = os.getpid()


async def after_fork(context):
    context.loop = asyncio.get_running_loop()
    context.queue = asyncio.Queue()
    context.queue.put_nowait("made in after_fork")


async def handler(context, event):
    item = await asyncio.wait_for(context.queue.get(), 5)
    context.queue.put_nowait(item)
    return "%s|same loop: %s|loaded elsewhere: %s" % (
        item, asyncio.get_running_loop() is context.loop, context.loaded_in != os.getpid())
