# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""A function whose init_context is async: it cannot be loaded before a fork."""


async def init_context(context):
    context.ready = True


def handler(context, event):
    return "never served"
