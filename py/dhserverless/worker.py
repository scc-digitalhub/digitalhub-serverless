# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Service worker: runs a handler behind dhgateway with the worker protocol.

    python -m dhserverless.worker --handler module:function --fd 3 --worker-id 0

The gateway starts one such process per worker and gives it one end of a
socket pair as file descriptor 3. See docs/spec/worker-protocol.md.

There are two ways of serving. A plain function that handles one event at a
time, the usual case, is served by a blocking loop: read an event, call the
handler, write the answer. An ``async def`` handler, or a concurrency above
one, is served by an asyncio loop, with plain functions on a thread pool.
"""

import argparse
import asyncio
import atexit
import concurrent.futures
import contextvars
import inspect
import os
import signal
import socket
import sys
import traceback

import dhserverless
from dhserverless import convert, loader, otel, protocol
from dhserverless.types import Context, Logger, TriggerInfo, current_trace

_DONE = object()

#: Bodies up to this size are written together with their header.
_JOIN_BELOW = 64 * 1024

EXIT_OK = 0
EXIT_PROTOCOL = 1
EXIT_INIT_FAILED = 2


def _describe(error):
    return "%s: %s" % (type(error).__name__, error)


def _frame(header, body=b""):
    """Return the pieces of a frame to write: one for a small body, two otherwise."""
    prefix = protocol.encode_prefix(header, len(body))
    if not body:
        return (prefix,)
    if len(body) < _JOIN_BELOW:
        return (prefix + bytes(body),)
    return (prefix, body)


class TooLarge(Exception):
    """An answer does not fit a frame."""


def _response_header(event_id, kind, status, content_type, headers):
    return {"t": kind, "id": event_id, "status": status, "content_type": content_type, "headers": headers}


class Worker(object):
    """What both ways of serving share: the handler, its context, initialisation."""

    def __init__(self, handler_reference, worker_id, concurrency=1):
        self.handler_reference = handler_reference
        self.worker_id = worker_id
        self.concurrency = max(1, concurrency)
        self.logger = Logger(worker_id=str(worker_id))
        self.context = None
        self.handler = None
        #: Largest frame the gateway accepts; it says so in hello.
        self.max_frame = protocol.MAX_FRAME_SIZE

    def load(self, send):
        """Import the handler and build the context. send(header) reports progress.
        Returns init_context, or None when the module has none."""
        send({"t": "status", "stage": "importing"})
        self.handler, init_context = loader.load_handler(self.handler_reference)
        self.context = Context(self.logger, self.worker_id, TriggerInfo())
        if init_context is not None:
            send({"t": "status", "stage": "init_context"})
        return init_context

    def fatal(self, error):
        details = traceback.format_exc()
        self.logger.error("Initialisation failed: %s\n%s", error, details)
        return {"t": "fatal", "message": _describe(error), "traceback": details}

    def ready(self):
        return {"t": "ready", "v": dhserverless.PROTOCOL_VERSION, "pid": os.getpid(), "concurrency": self.concurrency}

    def check_hello(self, header):
        if header.get("t") != "hello" or header.get("v") != dhserverless.PROTOCOL_VERSION:
            return {"t": "fatal", "message": "unsupported protocol: %r" % (header,), "traceback": ""}
        self.worker_id = header.get("worker_id", self.worker_id)
        self.logger = Logger(worker_id=str(self.worker_id))
        if isinstance(header.get("max_frame"), int) and header["max_frame"] > protocol.MAX_HEADER_SIZE:
            self.max_frame = header["max_frame"]
        return None

    def fit(self, payload):
        """Return payload, or raise TooLarge when it does not fit a frame: the
        gateway would close the connection on it, and with it fail every
        event the worker is handling."""
        limit = self.max_frame - protocol.MAX_HEADER_SIZE
        if len(payload) > limit:
            raise TooLarge("an answer of %d bytes does not fit a frame: at most %d bytes" % (len(payload), limit))
        return payload

    def call(self, event, trace, traceparent):
        """Call a plain handler with the trace of the event as the current one."""
        reset = current_trace.set(trace)
        token = otel.attach(traceparent)
        try:
            return self.handler(self.context, event)
        finally:
            otel.detach(token)
            current_trace.reset(reset)

    def failed(self, event_id, error):
        """Log the failure of a handler and return the frame that reports it."""
        details = traceback.format_exc()
        self.logger.error_with("Handler failed", event_id=event_id, error=_describe(error))
        return {"t": "error", "id": event_id, "message": str(error), "traceback": details}


class Channel(object):
    """Frames over a blocking socket."""

    def __init__(self, connection):
        self._socket = connection
        self._reader = connection.makefile("rb", buffering=64 * 1024)
        #: Largest frame to accept; the worker sets it after hello.
        self.max_frame = protocol.MAX_FRAME_SIZE

    def send(self, header, body=b""):
        for piece in _frame(header, body):
            self._socket.sendall(piece)

    def _read(self, count):
        data = self._reader.read(count)
        if len(data) < count:
            raise EOFError()
        return data

    def read_frame(self):
        header_length, body_length = protocol.decode_lengths(self._read(8), self.max_frame)
        header = protocol.decode_header(self._read(header_length))
        return header, (self._read(body_length) if body_length else b"")

    def buffered(self):
        """Return, and consume, what was read from the socket and not yet used.
        The socket is left non-blocking, for an event loop to take over."""
        self._socket.setblocking(False)
        try:
            # with nothing buffered this tries one read, which must not wait
            pending = self._reader.peek(1)
        except BlockingIOError:
            pending = b""
        return self._reader.read(len(pending)) if pending else b""


class BlockingServer(object):
    """Serves a plain handler, one event at a time, without an event loop."""

    def __init__(self, worker, channel):
        self._worker = worker
        self._channel = channel
        self._send = channel.send
        self._loop = None  # made when a handler returns something to await

    def _await(self, awaitable):
        if self._loop is None:
            self._loop = asyncio.new_event_loop()
        return self._loop.run_until_complete(awaitable)

    def serve(self, init_context):
        """Run init_context, then answer events. Returns the exit status."""
        worker = self._worker
        try:
            if init_context is not None:
                result = init_context(worker.context)
                if inspect.isawaitable(result):
                    self._await(result)
        except BaseException as error:  # SystemExit and KeyboardInterrupt included: the worker cannot serve
            self._send(worker.fatal(error))
            return EXIT_INIT_FAILED
        self._send(worker.ready())

        while True:
            try:
                header, body = self._channel.read_frame()
            except EOFError:
                return EXIT_OK  # the gateway closed the connection: same as stop
            except protocol.ProtocolError as error:
                worker.logger.error("Invalid frame from the gateway: %s", error)
                return EXIT_PROTOCOL
            kind = header["t"]
            if kind == "event":
                self._handle(header, body)
            elif kind == "stop":
                return EXIT_OK
            # a handler that runs cannot be cancelled; drain and unknown types need no action

    def _handle(self, header, body):
        worker = self._worker
        event_id = header.get("id")
        traceparent = header.get("traceparent")
        try:
            event = loader.build_event(header, body)
            output = worker.call(event, loader.parse_traceparent(traceparent), traceparent)
            if inspect.isawaitable(output):
                output = self._await(output)
            if convert.is_stream(output):
                self._send_stream(event_id, output)
                return
            status, content_type, headers, payload = convert.to_response(output)
            worker.fit(payload)
        except Exception as error:
            self._send(worker.failed(event_id, error))
            return
        self._send(_response_header(event_id, "response", status, content_type, headers), payload)

    def _send_stream(self, event_id, output):
        status, content_type, headers = convert.stream_head(output)
        items = output.body if isinstance(output, self._worker.context.Response) else output
        if inspect.isasyncgen(items):
            items = self._drain_async(items)
        head = _response_header(event_id, "chunk", status, content_type, headers)
        for item in items:
            self._send(head, self._worker.fit(convert.to_chunk(item)))
            head = {"t": "chunk", "id": event_id}
        if "status" in head:  # an empty stream still has a head
            self._send(head)
        self._send({"t": "end", "id": event_id})

    def _drain_async(self, items):
        while True:
            try:
                yield self._await(items.__anext__())
            except StopAsyncIteration:
                return


class AsyncServer(object):
    """Serves an async handler, or several events at a time, on an asyncio loop."""

    def __init__(self, worker):
        self._worker = worker
        self._handler_is_async = inspect.iscoroutinefunction(worker.handler)
        self._writer = None
        self._executor = None
        self._tasks = {}
        self._running = set()  # ids of the events whose handling has begun
        self._cancelled = set()  # ids cancelled before their handling began

    async def _send(self, header, body=b""):
        for piece in _frame(header, body):
            self._writer.write(piece)
        await self._writer.drain()

    async def serve(self, reader, writer, init_context):
        """Run init_context on the loop that serves, then answer events.
        Returns the exit status."""
        worker = self._worker
        self._writer = writer
        try:
            self._executor = concurrent.futures.ThreadPoolExecutor(
                max_workers=worker.concurrency, thread_name_prefix="handler"
            )
            if init_context is not None:
                result = init_context(worker.context)
                if inspect.isawaitable(result):
                    await result
        except BaseException as error:  # SystemExit and KeyboardInterrupt included: the worker cannot serve
            await self._send(worker.fatal(error))
            return EXIT_INIT_FAILED
        await self._send(worker.ready())

        while True:
            try:
                header, body = await protocol.read_frame(reader, worker.max_frame)
            except asyncio.IncompleteReadError:
                break  # the gateway closed the connection: same as stop
            except protocol.ProtocolError as error:
                worker.logger.error("Invalid frame from the gateway: %s", error)
                return EXIT_PROTOCOL
            kind = header["t"]
            if kind == "event":
                event_id = header.get("id")
                task = asyncio.ensure_future(self._handle(header, body))
                self._tasks[event_id] = task
                task.add_done_callback(lambda _, done_id=event_id: self._tasks.pop(done_id, None))
            elif kind == "cancel":
                event_id = header.get("id")
                task = self._tasks.get(event_id)
                if task is None:
                    pass  # already answered
                elif event_id not in self._running:
                    # cancelling a task that has not begun would skip its last frame
                    self._cancelled.add(event_id)
                elif self._handler_is_async:
                    task.cancel()  # only an async handler can be interrupted
            elif kind == "stop":
                break
            # drain needs no action: the gateway stops sending events; unknown types are ignored

        if self._tasks:
            await asyncio.wait(list(self._tasks.values()), timeout=5)
        return EXIT_OK

    async def _handle(self, header, body):
        worker = self._worker
        event_id = header.get("id")
        traceparent = header.get("traceparent")
        trace = loader.parse_traceparent(traceparent)
        self._running.add(event_id)
        try:
            if event_id in self._cancelled:
                raise asyncio.CancelledError()
            event = loader.build_event(header, body)
            if self._handler_is_async:
                reset = current_trace.set(trace)
                token = otel.attach(traceparent)
                try:
                    output = await worker.handler(worker.context, event)
                finally:
                    otel.detach(token)
                    current_trace.reset(reset)
            else:
                output = await asyncio.get_running_loop().run_in_executor(
                    self._executor, worker.call, event, trace, traceparent
                )
                if inspect.isawaitable(output):
                    output = await output
            if convert.is_stream(output):
                await self._send_stream(event_id, output)
            else:
                status, content_type, headers, payload = convert.to_response(output)
                await self._send(
                    _response_header(event_id, "response", status, content_type, headers), worker.fit(payload)
                )
        except asyncio.CancelledError:
            # the client is gone: the gateway discards the answer, but it waits
            # for one to know that the event no longer occupies the worker
            try:
                await self._send({"t": "error", "id": event_id, "message": "cancelled", "traceback": ""})
            except (ConnectionError, OSError):
                pass
        except Exception as error:
            try:
                await self._send(worker.failed(event_id, error))
            except (ConnectionError, OSError):
                pass
        finally:
            self._running.discard(event_id)
            self._cancelled.discard(event_id)

    async def _send_stream(self, event_id, output):
        status, content_type, headers = convert.stream_head(output)
        items = output.body if isinstance(output, self._worker.context.Response) else output
        head = _response_header(event_id, "chunk", status, content_type, headers)

        if inspect.isasyncgen(items):
            async for item in items:
                await self._send(head, self._worker.fit(convert.to_chunk(item)))
                head = {"t": "chunk", "id": event_id}
        else:
            # a plain generator may block between items: advance it in the pool
            loop = asyncio.get_running_loop()
            context = contextvars.copy_context()
            while True:
                item = await loop.run_in_executor(self._executor, context.run, next, items, _DONE)
                if item is _DONE:
                    break
                await self._send(head, self._worker.fit(convert.to_chunk(item)))
                head = {"t": "chunk", "id": event_id}
        if "status" in head:  # an empty stream still has a head
            await self._send(head)
        await self._send({"t": "end", "id": event_id})


def serve(connection, handler_reference, worker_id, concurrency=1):
    """Serve the connection until the gateway stops the worker. Returns the exit status."""
    worker = Worker(handler_reference, worker_id, concurrency)
    channel = Channel(connection)
    try:
        header, _ = channel.read_frame()
    except (EOFError, protocol.ProtocolError) as error:
        worker.logger.error("No hello from the gateway: %s", error)
        return EXIT_PROTOCOL
    refusal = worker.check_hello(header)
    if refusal:
        channel.send(refusal)
        return EXIT_PROTOCOL
    channel.max_frame = worker.max_frame
    try:
        init_context = worker.load(channel.send)
    except BaseException as error:  # SystemExit and KeyboardInterrupt included: the worker cannot serve
        channel.send(worker.fatal(error))
        return EXIT_INIT_FAILED

    if not inspect.iscoroutinefunction(worker.handler) and worker.concurrency == 1:
        try:
            return BlockingServer(worker, channel).serve(init_context)
        except OSError:
            # the gateway is gone, in the middle of a frame: nothing is left to serve
            return EXIT_OK

    async def run():
        ahead = channel.buffered()
        reader, writer = await asyncio.open_connection(sock=connection, limit=worker.max_frame)
        if ahead:
            reader.feed_data(ahead)
        try:
            return await AsyncServer(worker).serve(reader, writer, init_context)
        finally:
            writer.close()

    return asyncio.run(run())


def main(argv=None):
    parser = argparse.ArgumentParser(prog="dhserverless.worker", description=__doc__.splitlines()[0])
    parser.add_argument("--handler", required=True, help="module:function")
    parser.add_argument("--fd", type=int, default=3, help="file descriptor of the connection to the gateway")
    parser.add_argument("--worker-id", type=int, default=0)
    parser.add_argument("--concurrency", type=int, default=1, help="events handled at the same time")
    arguments = parser.parse_args(argv)

    # the gateway decides when the worker stops: an interrupt of the terminal's
    # process group must not kill it before in-flight events are answered
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    # the home directory holds the handler, as the current directory does
    if "" not in sys.path:
        sys.path.insert(0, "")
    connection = socket.socket(fileno=arguments.fd)
    status = serve(connection, arguments.handler, arguments.worker_id, arguments.concurrency)
    leave(status)


def leave(status):
    """End the process without waiting for threads a handler may have left
    running, but not without what the function registered to run at exit:
    its own telemetry and log handlers flush there."""
    try:
        atexit._run_exitfuncs()
    except Exception:  # a failing exit handler must not keep the worker alive
        traceback.print_exc()
    sys.stdout.flush()
    sys.stderr.flush()
    os._exit(status)


if __name__ == "__main__":
    main()
