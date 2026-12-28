# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Talks to the WebSocket server directly and through the gateway, with the
websockets package as a client, and compares what it sees.

    python check.py <port of the server> <port of the gateway> <port of the health endpoint>
"""

import asyncio
import os
import sys
import urllib.request

from websockets.asyncio.client import connect
from websockets.exceptions import ConnectionClosed

failures = []


def check(what, condition, detail=""):
    print("%s      %s%s" % ("ok" if condition else "FAILED", what, (": " + str(detail)) if detail and not condition else ""))
    if not condition:
        failures.append(what)


async def session(port):
    """One conversation, and everything a client can tell of it."""
    seen = {}
    async with connect("ws://127.0.0.1:%d/rooms/blue?since=10" % port, subprotocols=["chat.v1", "chat.v2"], max_size=16 << 20) as socket:
        seen["subprotocol"] = socket.subprotocol
        seen["extensions"] = socket.response.headers.get("Sec-WebSocket-Extensions", "")
        seen["joined"] = await socket.recv()
        answers = []
        for text in ["one", "due", "tre", "caffè 東京"]:
            await socket.send(text)
            answers.append(await socket.recv())
        seen["answers"] = answers
        # a megabyte of bytes that do not compress, and one that does
        noise = os.urandom(1 << 20)
        await socket.send(noise)
        seen["noise"] = (await socket.recv()) == noise
        zeros = bytes(4 << 20)
        await socket.send(zeros)
        seen["zeros"] = (await socket.recv()) == zeros
        # many small messages, sent without waiting for the answers
        for index in range(500):
            await socket.send("m%d" % index)
        seen["burst"] = [await socket.recv() for _ in range(500)] == ["blue: m%d" % index for index in range(500)]
        # the pings of the server arrive, and its own are answered
        pong = await socket.ping()
        seen["latency"] = (await asyncio.wait_for(pong, 5)) >= 0
        await asyncio.sleep(1.2)  # two pings of the server, answered by the library
        await socket.send("bye")
        try:
            await socket.recv()
        except ConnectionClosed as closed:
            seen["close"] = (closed.rcvd.code, closed.rcvd.reason)
    return seen


async def main(server, gateway, health):
    direct = await session(server)
    relayed = await session(gateway)
    check("the handshake is the server's: subprotocol %s, %s" % (relayed["subprotocol"], relayed["extensions"]),
          relayed["subprotocol"] == "chat.v2" and "permessage-deflate" in relayed["extensions"], relayed)
    check("the server speaks first, and names the room of the path", relayed["joined"] == direct["joined"], relayed["joined"])
    check("text messages come back, in any alphabet", relayed["answers"] == direct["answers"] and relayed["answers"][3] == "blue: caffè 東京", relayed["answers"])
    check("a megabyte of bytes comes back as it was", relayed["noise"])
    check("four megabytes in one message come back as they were", relayed["zeros"])
    check("500 messages sent at once are answered in order", relayed["burst"])
    check("pings pass in both directions", relayed["latency"])
    check("the server closes with its own status and reason: %s" % (relayed.get("close"),),
          relayed.get("close") == direct.get("close") == (4001, "left blue after 507 messages"), relayed.get("close"))

    # a third and a fourth client at once: a connection is a call in flight
    offered = ["chat.v2"]
    async with connect("ws://127.0.0.1:%d/rooms/red" % gateway, subprotocols=offered) as first, \
            connect("ws://127.0.0.1:%d/rooms/green" % gateway, subprotocols=offered) as second:
        await first.recv()
        await second.recv()
        await first.send("x")
        await second.send("y")
        check("two clients have a room each", (await first.recv(), await second.recv()) == ("red: x", "green: y"))

    # a client the server refuses is refused by the server, in its words
    try:
        async with connect("ws://127.0.0.1:%d/rooms/red" % gateway):
            refused = None
    except Exception as error:  # the handshake failed
        refused = str(error)
    try:
        async with connect("ws://127.0.0.1:%d/rooms/red" % server):
            refused_directly = None
    except Exception as error:
        refused_directly = str(error)
    check("a handshake the server refuses is refused the same: %s" % refused, refused is not None and refused == refused_directly, refused_directly)

    metrics = urllib.request.urlopen("http://127.0.0.1:%d/metrics" % health).read().decode()
    counted = {}
    for line in metrics.splitlines():
        if line.startswith("dh_websocket_messages_total{"):
            direction = line.split('direction="')[1].split('"')[0]
            counted[direction] = int(float(line.rsplit(" ", 1)[1]))
    # the first session: 507 messages each way, the greeting among those of
    # the server and the goodbye among those of the client; the two clients:
    # one each way and a greeting
    check("the messages are counted: %s" % counted, counted == {"received": 507 + 2, "sent": 507 + 4}, counted)
    if failures:
        sys.exit("%d checks failed" % len(failures))


if __name__ == "__main__":
    asyncio.run(main(int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])))
