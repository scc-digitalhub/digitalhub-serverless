# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Python side of the DigitalHub serverless gateway.

The package runs a user function behind ``dhgateway``: as a service worker
(``python -m dhserverless.worker``), driven with the worker protocol, or as a
job (``python -m dhserverless.job``), run once to completion. It has no
dependencies outside the standard library.
"""

from dhserverless.types import Context, Event, Logger, Response, TriggerInfo

__all__ = ["Context", "Event", "Logger", "Response", "TriggerInfo", "PROTOCOL_VERSION"]

#: Version of the worker protocol this package speaks.
PROTOCOL_VERSION = 1
