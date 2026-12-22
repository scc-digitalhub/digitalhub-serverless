# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""An async function whose handler needs what init_context made on its loop."""

import asyncio
import os


async def init_context(context):
    context.loop = asyncio.get_running_loop()
    context.queue = asyncio.Queue()
    context.queue.put_nowait("made in init_context")


async def handler(context, event):
    same_loop = asyncio.get_running_loop() is context.loop
    item = await asyncio.wait_for(context.queue.get(), 5)
    context.queue.put_nowait(item)
    answer = "%s|same loop: %s|closed: %s" % (item, same_loop, context.loop.is_closed())
    marker = os.environ.get("JOB_OUTPUT")
    if marker:
        with open(marker, "w") as output:
            output.write(answer)
    return answer


async def stream(context, event):
    async def items():
        yield "a"
        marker = os.environ.get("JOB_OUTPUT")
        if marker:
            with open(marker, "w") as output:
                output.write("stream ran to the end")

    return items()
