# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
PACKAGE_ROOT = os.path.dirname(HERE)
HANDLERS = os.path.join(HERE, "handlers")

for path in (PACKAGE_ROOT, HANDLERS):
    if path not in sys.path:
        sys.path.insert(0, path)
