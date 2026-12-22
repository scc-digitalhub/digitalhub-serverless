# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Async handler that waits on simulated I/O."""

import asyncio


async def handler(context, event):
    await asyncio.sleep(0.1)
    return "ok"
