# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Async handler used by the behaviour tests."""

import asyncio


async def handler(context, event):
    await asyncio.sleep(0.01)
    return {"async": True, "path": event.path}
