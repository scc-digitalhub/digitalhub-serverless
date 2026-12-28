# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""A WebSocket server of its own, as the websocket interface is put in front
of: written with the websockets package, with what such servers do. It
negotiates a subprotocol and compression, pings its clients, speaks first,
has a room for each path, and closes with a status and a reason of its own.

    python server.py 19090
"""

import asyncio
import json
import sys

from websockets.asyncio.server import serve
from websockets.exceptions import ConnectionClosed


async def room(connection):
    name = connection.request.path.split("?")[0].rsplit("/", 1)[-1]
    await connection.send(json.dumps({"type": "joined", "room": name, "subprotocol": connection.subprotocol}))
    count = 0
    try:
        async for message in connection:
            count += 1
            if message == "bye":
                await connection.close(4001, "left %s after %d messages" % (name, count))
                return
            if isinstance(message, bytes):
                # a binary message comes back as it is
                await connection.send(message)
            else:
                await connection.send("%s: %s" % (name, message))
    except ConnectionClosed:
        pass


async def main(port):
    async with serve(room, "127.0.0.1", port, subprotocols=["chat.v2", "chat.v1"], ping_interval=0.5, max_size=16 << 20):
        await asyncio.get_running_loop().create_future()


if __name__ == "__main__":
    asyncio.run(main(int(sys.argv[1])))
