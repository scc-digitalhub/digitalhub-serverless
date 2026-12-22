# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handlers for the media benchmarks."""

import array
import io
import json


def jpeg(context, event):
    """Decode a JPEG frame and encode it again. Needs Pillow."""
    from PIL import Image

    image = Image.open(io.BytesIO(event.body))
    image.load()
    output = io.BytesIO()
    image.save(output, format="JPEG", quality=85)
    return context.Response(
        body=output.getvalue(),
        headers={},
        content_type="image/jpeg",
        status_code=200,
    )


def audio(context, event):
    """Read a window of 16-bit PCM and report its size and peak."""
    pcm = bytes(event.body)
    samples = array.array("h")
    samples.frombytes(pcm[: len(pcm) // 2 * 2])
    peak = max(max(samples), -min(samples)) if samples else 0
    return context.Response(
        body=json.dumps({"bytes": len(pcm), "peak": peak}),
        headers={},
        content_type="application/json",
        status_code=200,
    )


# Bar code written by test/bench/genvideo in the top-left corner of each frame.
BARCODE_BITS = 16
BARCODE_SQUARE = 40
BARCODE_LEFT = 8
BARCODE_TOP = 8


def video(context, event):
    """Decode a JPEG frame of the synthetic video and read its frame index.
    Needs Pillow."""
    from PIL import Image

    image = Image.open(io.BytesIO(event.body)).convert("L")
    rows = []
    for row in range(2):
        value = 0
        for bit in range(BARCODE_BITS):
            x = BARCODE_LEFT + bit * BARCODE_SQUARE + BARCODE_SQUARE // 2
            y = BARCODE_TOP + row * BARCODE_SQUARE + BARCODE_SQUARE // 2
            value = (value << 1) | (1 if image.getpixel((x, y)) > 127 else 0)
        rows.append(value)
    # the second row is the complement of the first
    valid = rows[0] ^ rows[1] == (1 << BARCODE_BITS) - 1
    return context.Response(
        body=json.dumps({"frame": rows[0], "valid": valid, "width": image.width, "height": image.height}),
        headers={},
        content_type="application/json",
        status_code=200,
    )
