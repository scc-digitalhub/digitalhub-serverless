# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Framing of the worker protocol, version 1 (docs/spec/worker-protocol.md).

A frame is two unsigned 32-bit big-endian lengths, a JSON header and a raw
body::

    header length | body length | header | body
"""

import json
import struct

_LENGTHS = struct.Struct(">II")

#: Largest header a peer may send.
MAX_HEADER_SIZE = 1 << 20
#: Largest frame, header plus body, a peer may send by default.
MAX_FRAME_SIZE = 64 << 20


class ProtocolError(Exception):
    """The peer sent something that is not a valid frame."""


def encode_prefix(header, body_length):
    """Return the bytes that precede the body of a frame."""
    encoded = json.dumps(header, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    return _LENGTHS.pack(len(encoded), body_length) + encoded


def encode(header, body=b""):
    """Return a whole frame. For large bodies write encode_prefix and the body
    separately, which avoids one copy."""
    return encode_prefix(header, len(body)) + bytes(body)


def decode_lengths(data, max_frame_size=MAX_FRAME_SIZE):
    """Check the first 8 bytes of a frame and return (header length, body length)."""
    header_length, body_length = _LENGTHS.unpack(data)
    if header_length == 0 or header_length > MAX_HEADER_SIZE:
        raise ProtocolError("invalid header length %d" % header_length)
    if header_length + body_length > max_frame_size:
        raise ProtocolError("frame of %d bytes exceeds the limit" % (header_length + body_length))
    return header_length, body_length


def decode_header(data):
    try:
        header = json.loads(data.decode("utf-8"))
    except (UnicodeDecodeError, ValueError) as error:
        raise ProtocolError("invalid header: %s" % error)
    if not isinstance(header, dict) or not isinstance(header.get("t"), str):
        raise ProtocolError("a header must be an object with a type")
    return header


def decode(data, max_frame_size=MAX_FRAME_SIZE):
    """Decode one whole frame held in memory and return (header, body)."""
    if len(data) < _LENGTHS.size:
        raise ProtocolError("truncated frame")
    header_length, body_length = decode_lengths(data[: _LENGTHS.size], max_frame_size)
    if len(data) != _LENGTHS.size + header_length + body_length:
        raise ProtocolError("frame length does not match its content")
    header_end = _LENGTHS.size + header_length
    return decode_header(data[_LENGTHS.size : header_end]), bytes(data[header_end:])


async def read_frame(reader, max_frame_size=MAX_FRAME_SIZE):
    """Read one frame from an asyncio stream and return (header, body).

    Raises asyncio.IncompleteReadError at the end of the stream.
    """
    header_length, body_length = decode_lengths(await reader.readexactly(_LENGTHS.size), max_frame_size)
    header = decode_header(await reader.readexactly(header_length))
    body = await reader.readexactly(body_length) if body_length else b""
    return header, body
