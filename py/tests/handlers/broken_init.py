# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

def init_context(context):
    raise RuntimeError("init failed")


def handler(context, event):
    return "never"
