# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

import json
import os

import pytest

from dhserverless import protocol

VECTORS = os.path.join(os.path.dirname(__file__), "..", "..", "docs", "spec", "worker-protocol-vectors.json")


def vectors():
    with open(VECTORS, encoding="utf-8") as source:
        return json.load(source)["frames"]


@pytest.mark.parametrize("vector", vectors(), ids=lambda vector: vector["name"])
def test_decodes_the_specification_vectors(vector):
    header, body = protocol.decode(bytes.fromhex(vector["frame_hex"]))
    assert header == vector["header"]
    assert body == bytes.fromhex(vector["body_hex"])


@pytest.mark.parametrize("vector", vectors(), ids=lambda vector: vector["name"])
def test_encoding_round_trips(vector):
    body = bytes.fromhex(vector["body_hex"])
    assert protocol.decode(protocol.encode(vector["header"], body)) == (vector["header"], body)


def test_rejects_invalid_frames():
    for frame in [
        b"\x00\x00",  # truncated
        b"\x00\x00\x00\x00\x00\x00\x00\x00",  # no header
        b"\x00\x00\x00\x02\x00\x00\x00\x00[]",  # header is not an object
        b"\x00\x00\x00\x02\x00\x00\x00\x00{}",  # no type
        b"\x00\x00\x00\x05\x00\x00\x00\x00{...}",  # not JSON
        protocol.encode({"t": "x"}) + b"extra",
    ]:
        with pytest.raises(protocol.ProtocolError):
            protocol.decode(frame)


def test_rejects_a_frame_over_the_limit():
    with pytest.raises(protocol.ProtocolError):
        protocol.decode(protocol.encode({"t": "event"}, b"x" * 100), max_frame_size=50)
