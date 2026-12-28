# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Service worker: runs a handler behind dhgateway with the worker protocol.

    python -m dhserverless.worker --handler module:function --fd 3 --worker-id 0

The gateway starts one such process per worker and gives it one end of a
socket pair as file descriptor 3. See docs/spec/worker-protocol.md.

    python -m dhserverless.worker --handler module:function --listen unix:///run/worker.sock

A worker that the gateway does not start listens instead, on a Unix socket
or on tcp://host:port, and the gateway connects to it: one connection at a
time, and another when that one has ended. The handler is loaded when the
first gateway says hello, once for the life of the process.

    python -m dhserverless.worker --handler module:function --preload --listen unix:///path

With --preload the process is not a worker but what workers are made from:
it loads the function, runs init_context, once, and forks a worker for each
connection of the gateway. What init_context left in memory, a model as a
rule, is shared by the workers for as long as they do not write to it. The
gateway adds --report-fd, where the process tells it of the workers it forked
and of how each ended.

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
import gc
import inspect
import os
import selectors
import signal
import socket
import stat
import sys
import threading
import time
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

#: How long a worker that listens waits for the hello of what connected, in
#: seconds. It serves one connection at a time: a peer that says nothing must
#: not keep the gateway waiting behind it.
HELLO_TIMEOUT = 5.0

#: Probes of a TCP connection to a gateway that says nothing: after this many
#: seconds of silence, every so many seconds, this many times. A gateway whose
#: host is gone closes nothing, and would be waited for without end.
KEEPALIVE_IDLE, KEEPALIVE_INTERVAL, KEEPALIVE_COUNT = 10, 5, 3


#: The signals this process handles, as a worker or as what forks workers.
_handled = set()
#: Whether the fork that is being made is that of a worker, which arranges
#: its signals itself.
_forking_a_worker = False
_watching_forks = False


def _handles(*signals):
    """Note that this process handles signals. A process it forks for itself,
    with multiprocessing for one, must not: see _in_a_fork."""
    global _watching_forks
    _handled.update(signals)
    if not _watching_forks:
        _watching_forks = True
        os.register_at_fork(after_in_child=_in_a_fork)


def _lead_group(pid):
    """Give a forked worker a process group of its own, as a worker that the
    gateway starts has: what ends the worker then ends what it started too. It
    is called on both sides of the fork, so that the group is there whichever
    side goes on first."""
    try:
        os.setpgid(pid, pid)
    except OSError:
        pass  # the other side did it, or the worker has ended already


def _in_a_fork():
    """Runs in every process forked from this one. What the function forks is
    not a worker: a signal sent to it is meant to end it, and must not be
    noted and waited with, as a worker does. Nor may it reach the worker: an
    event loop has signals written to a descriptor, which a fork shares, and
    the worker would take the signal of its child for its own."""
    if _forking_a_worker:
        return
    try:
        signal.set_wakeup_fd(-1)
        for number in _handled:
            signal.signal(number, signal.SIG_DFL)
    except (ValueError, OSError):
        pass  # not for this module to fail the fork of the function
    _handled.clear()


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
        #: init_context of the handler module, once it is loaded, and whether
        #: it has run: it runs once, however many connections are served.
        self.init_context = None
        self.initialised = False
        #: What outlives a connection of a worker that listens: the loop that
        #: awaits for a plain handler, the threads of plain handlers.
        self.loop = None
        self.executor = None
        #: after_fork of the handler module, until it has run: once in each
        #: worker, after init_context and before the worker is ready. In a
        #: worker that was forked from a process that had loaded the function
        #: that is after the fork, which gives it its name; in any other it
        #: follows init_context at once, so that a function is the same
        #: whether its workers are forked or not.
        self.after_fork = None

    def load(self, send):
        """Import the handler and build the context. send(header) reports progress.
        Returns init_context, or None when the module has none."""
        send({"t": "status", "stage": "importing"})
        self.handler, init_context = loader.load_handler(self.handler_reference)
        self.context = Context(self.logger, self.worker_id, TriggerInfo())
        self.after_fork = loader.load_hook(self.handler_reference, "after_fork")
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
        # the limit of this gateway, not of the one before it
        self.max_frame = protocol.MAX_FRAME_SIZE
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

    def await_frame(self):
        """Wait until a byte of the next frame is there, or the connection
        has ended, without taking anything."""
        self._reader.peek(1)

    def ahead(self):
        """Whether bytes of a frame are there to read, without waiting."""
        self._socket.setblocking(False)
        try:
            return bool(self._reader.peek(1))
        except (BlockingIOError, OSError):
            return False
        finally:
            self._socket.setblocking(True)

    def close(self):
        """Close the connection. The socket alone would stay open for as long
        as the reader made of it does."""
        try:
            self._reader.close()
        except OSError:
            pass
        self._socket.close()

    def buffered(self):
        """Return, and consume, what was read from the socket and not yet used.
        The socket is left non-blocking, for an event loop to take over."""
        self._socket.setblocking(False)
        try:
            # with nothing buffered this tries one read, which must not wait
            pending = self._reader.peek(1)
        except BlockingIOError:
            pending = b""
        ahead = self._reader.read(len(pending)) if pending else b""
        # the reader is done with: while it lives, closing the socket would
        # not close the connection
        self._reader.close()
        return ahead


class Stopped(BaseException):
    """The worker was asked to stop while it had nothing in flight."""


class Control(object):
    """How a worker that listens is stopped by a signal: at once when it has
    nothing in flight, and after the event it is handling otherwise.

    idle is set while the worker waits, for a connection, for a hello, for
    the next event, or loads the function: a signal then ends the wait. At
    any other time the signal is noted, and the worker stops when it is back
    to waiting.

    A wait is written ``with control:``. The worker is said to be idle
    first, and whether it is to stop is looked at after: a signal that fell
    just before the wait is seen by the look, and one that falls from then
    on ends the wait itself. In the other order a signal between the two
    would be noted and end nothing."""

    def __init__(self):
        self.stopping = False
        self.idle = False

    def stop(self, *_):
        self.stopping = True
        if self.idle:
            raise Stopped()

    def __enter__(self):
        self.idle = True
        try:
            if self.stopping:
                raise Stopped()
        except Stopped:
            self.idle = False
            raise
        return self

    def __exit__(self, *_):
        self.idle = False
        return False


class BlockingServer(object):
    """Serves a plain handler, one event at a time, without an event loop."""

    def __init__(self, worker, channel, control=None):
        self._worker = worker
        self._channel = channel
        self._send = channel.send
        self._control = control
        #: Whether the gateway asked the worker to stop, with a stop frame.
        self.stopped = False

    def _await(self, awaitable):
        worker = self._worker
        if worker.loop is None:  # made when a handler returns something to await
            worker.loop = asyncio.new_event_loop()
        return worker.loop.run_until_complete(awaitable)

    def serve(self, init_context):
        """Run init_context, unless it has run, then answer events. Returns
        the exit status."""
        worker = self._worker
        control = self._control
        if not worker.initialised:
            try:
                if init_context is None:
                    pass
                elif control is None:
                    result = init_context(worker.context)
                    if inspect.isawaitable(result):
                        self._await(result)
                else:
                    with control:  # no event is in flight: a signal ends it
                        result = init_context(worker.context)
                        if inspect.isawaitable(result):
                            self._await(result)
            except Stopped:
                raise
            except BaseException as error:  # SystemExit and KeyboardInterrupt included: the worker cannot serve
                try:
                    self._send(worker.fatal(error))
                except OSError:
                    pass  # the gateway is gone: the log has what failed
                return EXIT_INIT_FAILED
            worker.initialised = True
        if worker.after_fork is not None:
            try:
                result = worker.after_fork(worker.context)
                if inspect.isawaitable(result):
                    self._await(result)
            except BaseException as error:  # the worker cannot serve
                try:
                    self._send(worker.fatal(error))
                except OSError:
                    pass
                return EXIT_INIT_FAILED
            worker.after_fork = None
        self._send(worker.ready())

        while True:
            if control is not None:
                if control.stopping:
                    return EXIT_OK
                # A signal ends the wait for the next frame, and nothing
                # else: once a frame is there it is read and its event
                # answered, and the worker stops after it.
                try:
                    with control:
                        self._channel.await_frame()
                except Stopped:
                    control.idle = False
                    if not self._channel.ahead():
                        raise
                    # a frame came with the signal: it is not dropped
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
                self.stopped = True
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
        #: Whether the gateway asked the worker to stop, with a stop frame.
        self.stopped = False

    async def _send(self, header, body=b""):
        for piece in _frame(header, body):
            self._writer.write(piece)
        await self._writer.drain()

    async def serve(self, reader, writer, init_context, greeted=True, stopping=None, hello_timeout=HELLO_TIMEOUT):
        """Run init_context on the loop that serves, unless it has run, then
        answer events. Returns the exit status.

        A worker that listens serves one connection after another on the same
        loop: for those after the first, greeted is false, and the hello of
        the gateway is read here. stopping is a future that is done when the
        worker was asked to stop by a signal: what is in flight is finished,
        and nothing more is read."""
        worker = self._worker
        self._writer = writer
        if not greeted:
            # the hello is waited for a while, and no longer than the worker
            # is to run: what connected may never say anything
            reading = asyncio.ensure_future(protocol.read_frame(reader, protocol.MAX_FRAME_SIZE))
            waited = {reading} if stopping is None else {reading, stopping}
            await asyncio.wait(waited, timeout=hello_timeout, return_when=asyncio.FIRST_COMPLETED)
            if not reading.done():
                reading.cancel()
                if stopping is None or not stopping.done():
                    worker.logger.error("No hello from the gateway in %s seconds", hello_timeout)
                return EXIT_PROTOCOL
            try:
                header, _ = reading.result()
            except (asyncio.IncompleteReadError, protocol.ProtocolError, ConnectionError) as error:
                worker.logger.error("No hello from the gateway: %s", error)
                return EXIT_PROTOCOL
            refusal = worker.check_hello(header)
            if refusal:
                await self._send(refusal)
                return EXIT_PROTOCOL
        if worker.executor is None:
            worker.executor = concurrent.futures.ThreadPoolExecutor(
                max_workers=worker.concurrency, thread_name_prefix="handler"
            )
        self._executor = worker.executor
        if not worker.initialised:
            try:
                if init_context is not None:
                    result = init_context(worker.context)
                    if inspect.isawaitable(result):
                        await result
            except BaseException as error:  # SystemExit and KeyboardInterrupt included: the worker cannot serve
                try:
                    await self._send(worker.fatal(error))
                except (ConnectionError, OSError):
                    pass  # the gateway is gone: the log has what failed
                return EXIT_INIT_FAILED
            worker.initialised = True
        if worker.after_fork is not None:
            # on the loop that serves: what it makes there, the handler finds
            try:
                result = worker.after_fork(worker.context)
                if inspect.isawaitable(result):
                    await result
            except BaseException as error:  # the worker cannot serve
                try:
                    await self._send(worker.fatal(error))
                except (ConnectionError, OSError):
                    pass
                return EXIT_INIT_FAILED
            worker.after_fork = None
        await self._send(worker.ready())

        while True:
            try:
                if stopping is None:
                    header, body = await protocol.read_frame(reader, worker.max_frame)
                else:
                    reading = asyncio.ensure_future(protocol.read_frame(reader, worker.max_frame))
                    await asyncio.wait({reading, stopping}, return_when=asyncio.FIRST_COMPLETED)
                    if not reading.done():
                        reading.cancel()
                        break
                    header, body = reading.result()
            except (asyncio.IncompleteReadError, ConnectionError):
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
                self.stopped = True
                break
            # drain needs no action: the gateway stops sending events; unknown types are ignored

        if self._tasks:
            if stopping is not None and stopping.done():
                # asked to stop by a signal, the worker finishes what it has,
                # as long as it takes: who stops it bounds the time
                await asyncio.wait(list(self._tasks.values()))
            elif stopping is None or self.stopped:
                await asyncio.wait(list(self._tasks.values()), timeout=5)
            # else the connection of a worker that listens ended: nobody is
            # left to answer, and the next gateway is not kept waiting
        return EXIT_OK

    def abandon(self):
        """Give up what is still in flight on a connection that has ended:
        nobody is left to answer. A plain handler that runs cannot be
        interrupted; what it returns is dropped."""
        for task in list(self._tasks.values()):
            task.cancel()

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
        init_context = worker.init_context = worker.load(channel.send)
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


def _forget_exit_handlers():
    """Drop what was registered to run at the exit of the process this one
    was forked from. Those handlers release what belongs to that process and
    is shared by all its workers, a temporary directory for one: the exit of
    one worker must not take it from the others. A worker runs at its exit
    what it registered itself, in after_fork or later.

    Some of what is dropped was registered by a library once, for the life
    of the process, on behalf of whatever comes later, and the library does
    not register it again. Those are put back, each without what it held for
    the process that was left: the flush of logging; the finalizers of
    weakref, which remove a TemporaryDirectory; the end of the processes that
    multiprocessing started."""
    atexit._clear()
    logging = sys.modules.get("logging")
    if logging is not None:
        atexit.register(logging.shutdown)
    finalize = getattr(sys.modules.get("weakref"), "finalize", None)
    if getattr(finalize, "_registered_with_atexit", False):
        # the finalizers that exist are of the other process: they stay for
        # the collector, and are not run at the exit of this one
        for finalizer in list(getattr(finalize, "_registry", ())):
            finalizer.atexit = False
        atexit.register(finalize._exitfunc)
    multiprocessing = sys.modules.get("multiprocessing.util")
    if hasattr(multiprocessing, "_exit_function"):
        # the processes the other one started are not this one's to end
        started = sys.modules.get("multiprocessing.process")
        if hasattr(started, "_children"):
            started._children = set()
        atexit.register(multiprocessing._exit_function)


def serve_preloading(listener, handler_reference, concurrency=1, hello_timeout=HELLO_TIMEOUT, report=None):
    """Load the function once, and fork a worker for each connection of the
    gateway. Returns the exit status of this process, which never serves an
    event itself; in a worker it does not return.

    The function is loaded when the first connection says hello, so that the
    gateway sees the progress, and init_context runs here, once. The workers
    are copies of this process as it is then: what init_context loaded is in
    their memory without having been loaded again, and stays shared between
    them for as long as they only read it. What does not survive a fork is
    for the function to make in after_fork(context), which runs in each
    worker: threads, an event loop and what belongs to one, connections, a
    GPU context.

    report, when given, is a file descriptor on which the process says, in
    frames without a body, which workers it forked and how each ended. The
    connection of a worker does not say that: a process the worker started
    holds it open after the worker is gone.

    The process is stopped by SIGTERM or SIGINT. It then accepts nothing,
    passes the stop on to its workers, which finish what they have in
    flight, and waits for them."""
    global _forking_a_worker
    worker = Worker(handler_reference, 0, concurrency)
    parent = os.getppid()
    control = Control()
    signal.signal(signal.SIGTERM, control.stop)
    signal.signal(signal.SIGINT, control.stop)
    _handles(signal.SIGTERM, signal.SIGINT)
    # What the loop waits for. Not select(), which takes no descriptor from
    # 1024 up: a function that keeps many files open leaves only such.
    waiting = selectors.DefaultSelector()
    waiting.register(listener, selectors.EVENT_READ)
    #: The workers that run: process id, and what the gateway calls the
    #: connection each was forked for.
    workers = {}
    #: The pipe a signal writes to, once the function is loaded.
    waker = None

    def tell(header):
        if report is None:
            return
        try:
            os.write(report, protocol.encode_prefix(header, 0))
        except OSError:
            pass  # the gateway is gone: its workers end with their connections

    def reap(wait=False):
        # The workers are this process's children: it is asked how they
        # ended, each by its number. Other children are the function's own,
        # a process that init_context started for one, and theirs to wait
        # for. This is called from the loop below and not from a handler of
        # SIGCHLD: a handler runs in the middle of whatever the loop is
        # doing, and what it logs would wait for the lock of a logger that
        # the loop holds at that moment, for good.
        for pid in list(workers):
            try:
                found, status = os.waitpid(pid, 0 if wait else os.WNOHANG)
            except ChildProcessError:
                found, status = pid, None  # it ended, and something else was told how
            if found == 0:
                continue
            ended = {"t": "exited", "link": workers.pop(pid), "pid": pid}
            if status is None:
                pass
            elif os.WIFSIGNALED(status):
                ended["signal"] = os.WTERMSIG(status)
                worker.logger.error("Worker process %d was ended by signal %d", pid, ended["signal"])
            else:
                ended["status"] = os.WEXITSTATUS(status)
                if ended["status"] != 0:
                    worker.logger.error("Worker process %d exited with status %d", pid, ended["status"])
            tell(ended)

    def wake_for_children():
        # The end of a worker ends the wait for a connection: the gateway
        # hears of it at once. A signal writes a byte to a pipe, and the
        # handler itself does nothing. When the function has its own
        # arrangements for the signal they are left alone, and the workers
        # are asked after once a second.
        if signal.getsignal(signal.SIGCHLD) != signal.SIG_DFL:
            return None
        ends = os.pipe()
        for end in ends:
            os.set_blocking(end, False)
        before = signal.set_wakeup_fd(ends[1], warn_on_full_buffer=False)
        if before != -1:
            signal.set_wakeup_fd(before)
            for end in ends:
                os.close(end)
            return None
        signal.signal(signal.SIGCHLD, lambda *_: None)
        _handles(signal.SIGCHLD)
        waiting.register(ends[0], selectors.EVENT_READ)
        return ends

    listener.settimeout(1.0)
    loaded = False
    while True:
        if os.getppid() != parent:
            break  # the gateway is gone: nobody will ask for a worker
        try:
            with control:
                readable = [key.fileobj for key, _ in waiting.select(1.0)]
        except Stopped:
            break
        if waker is not None and waker[0] in readable:
            try:
                os.read(waker[0], 4096)
            except OSError:
                pass
        reap()
        if listener not in readable:
            continue
        try:
            connection, _ = listener.accept()
        except socket.timeout:
            continue
        except OSError as error:
            # out of file descriptors, as a rule: said, and not in a loop
            worker.logger.error("A connection could not be accepted: %s", _describe(error))
            time.sleep(0.1)
            continue
        keep_alive(connection)
        connection.settimeout(hello_timeout)
        channel = Channel(connection)
        try:
            with control:
                header, _ = channel.read_frame()
            connection.settimeout(None)
        except Stopped:
            channel.close()
            break
        except (EOFError, OSError, protocol.ProtocolError) as error:
            worker.logger.error("No hello from the gateway: %s", _describe(error))
            channel.close()
            continue
        refusal = worker.check_hello(header)
        if refusal:
            try:
                channel.send(refusal)
            except OSError:
                pass
            channel.close()
            continue
        channel.max_frame = worker.max_frame

        if not loaded:
            try:
                with control:  # the code of the function: a signal ends it
                    init_context = worker.load(channel.send)
                    if init_context is not None:
                        if inspect.iscoroutinefunction(init_context):
                            raise TypeError(
                                "with preload, init_context runs before the workers are forked and must be a plain "
                                "function: what an async one makes belongs to an event loop, which a fork does not "
                                "carry over. Make such things in after_fork(context), which may be async and runs "
                                "in each worker"
                            )
                        result = init_context(worker.context)
                        if inspect.isawaitable(result):
                            raise TypeError("with preload, init_context must not return something to await")
            except Stopped:
                channel.close()
                break
            except BaseException as error:  # the function cannot be served
                try:
                    channel.send(worker.fatal(error))
                except OSError:
                    pass
                return EXIT_INIT_FAILED
            worker.initialised = True
            threads = threading.active_count() - 1
            if threads > 0:
                worker.logger.warn(
                    "init_context left %d thread(s) running. The workers are forked from this process and do not "
                    "have them: start threads in after_fork(context)", threads
                )
            # What was loaded is not looked at by the collector again: its
            # pages stay as they are, and shared, in the workers.
            gc.collect()
            gc.freeze()
            waker = wake_for_children()
            loaded = True

        # what the gateway calls this connection, when it wants to be told
        # of the worker made for it
        link = header.get("link")
        _forking_a_worker = True
        try:
            pid = os.fork()
        except OSError as error:
            # No more processes, or no more memory: this worker is not made.
            # Those that run go on, and so does what holds the function,
            # which was loaded once and would have to be loaded again. The
            # gateway asks again, after a while.
            worker.logger.error("A worker could not be forked: %s", _describe(error))
            try:
                channel.send({"t": "fatal", "message": "the worker could not be forked: %s" % _describe(error),
                              "traceback": ""})
            except OSError:
                pass
            channel.close()
            tell({"t": "exited", "link": link})
            continue
        finally:
            _forking_a_worker = False  # in the worker too: what it forks is not one
        if pid == 0:
            # the worker: this connection, and nothing of the process it came from
            status = EXIT_PROTOCOL
            try:
                _lead_group(0)
                try:
                    waiting.close()
                except OSError:
                    pass  # some kinds are not carried over a fork
                listener.close()
                if waker is not None:
                    signal.set_wakeup_fd(-1)
                    signal.signal(signal.SIGCHLD, signal.SIG_DFL)
                    for end in waker:
                        os.close(end)
                if report is not None:
                    os.close(report)
                # ignored, as in a worker the gateway starts, and by what the
                # worker starts as there; SIGTERM is the worker's to handle
                signal.signal(signal.SIGINT, signal.SIG_IGN)
                _handled.clear()
                _handles(signal.SIGTERM)
                _forget_exit_handlers()
                worker.context.worker_id = str(worker.worker_id)
                worker.context.logger = worker.logger
                status = _serve_forked(worker, connection, channel, control)
            except BaseException:  # nothing of a worker returns into the loop of its parent
                traceback.print_exc()
            finally:
                leave(status)
        workers[pid] = link
        _lead_group(pid)  # before anybody is told of the worker
        tell({"t": "forked", "link": link, "pid": pid})
        channel.close()  # the worker has its own

    # Stopped: no worker is made any more, and those that run are told. They
    # finish what they have, as long as it takes: who stops this process
    # bounds the time.
    waiting.close()
    listener.close()
    for pid in workers:
        try:
            os.kill(pid, signal.SIGTERM)
        except OSError:
            pass
    reap(wait=True)
    return EXIT_OK


def _serve_forked(worker, connection, channel, control):
    """Serve the connection in a worker that was forked: the function is
    loaded, the gateway has said hello. control is the one of the process the
    worker was forked from, and with it what handles SIGTERM: a stop that
    fell since the fork is known to it. The worker stops as one that listens
    does, after what it has in flight."""
    if not inspect.iscoroutinefunction(worker.handler) and worker.concurrency == 1:
        try:
            return BlockingServer(worker, channel, control).serve(None)
        except Stopped:
            return EXIT_OK
        except OSError:
            return EXIT_OK  # the gateway is gone, in the middle of a frame

    async def run():
        loop = asyncio.get_running_loop()
        stopping = loop.create_future()

        def stop():
            if not stopping.done():
                stopping.set_result(None)

        loop.add_signal_handler(signal.SIGTERM, stop)
        _handles(signal.SIGTERM)
        if control.stopping:
            stop()
        ahead = channel.buffered()
        reader, writer = await asyncio.open_connection(sock=connection, limit=worker.max_frame)
        if ahead:
            reader.feed_data(ahead)
        try:
            return await AsyncServer(worker).serve(reader, writer, None, stopping=stopping)
        finally:
            writer.close()

    return asyncio.run(run())


def is_loopback(host):
    """Whether a host a worker listens on is reached from its own machine, or
    pod, only."""
    host = host.strip("[]")
    return host == "localhost" or host == "::1" or host.startswith("127.")


def open_listener(address, mode=None):
    """Listen where address says: unix:///path/of/socket or tcp://host:port.
    Returns the socket and, for a Unix socket, its path and what identifies
    the file made there. mode, when given, is set on the socket file."""
    if address.startswith("unix://"):
        path = address[len("unix://") :]
        if not path.startswith("/") or path.endswith("/"):
            raise ValueError("the path of a Unix socket is absolute and names a file, as in unix:///run/worker.sock: %r" % address)
        try:
            found = os.lstat(path)
        except FileNotFoundError:
            found = None
        if found is not None:
            if not stat.S_ISSOCK(found.st_mode):
                # a path that is wrong must not cost the file that is there
                raise ValueError("%s exists and is not a socket: it is not removed" % path)
            os.unlink(path)  # what a worker before this one left
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        listener.bind(path)
        if mode is not None:
            os.chmod(path, mode)
        # one connection is served at a time, or one worker forked at a time:
        # those that come meanwhile wait here, and are not refused
        listener.listen(128)
        made = os.lstat(path)
        return listener, path, (made.st_dev, made.st_ino)
    if address.startswith("tcp://"):
        host, separator, port = address[len("tcp://") :].rpartition(":")
        if not separator or not host or not port.isdigit() or not 0 < int(port) < 65536:
            raise ValueError("a TCP address is tcp://host:port, with a port from 1 to 65535: %r" % address)
        listener = socket.socket(socket.AF_INET6 if ":" in host else socket.AF_INET, socket.SOCK_STREAM)
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        listener.bind((host.strip("[]"), int(port)))
        listener.listen(1)
        return listener, None, None
    raise ValueError("an address is unix:///path or tcp://host:port: %r" % address)


def remove_socket(path, made):
    """Remove the socket file of this worker, and of no other: a worker that
    replaced this one on the same path has made its own there."""
    try:
        found = os.lstat(path)
        if (found.st_dev, found.st_ino) == made:
            os.unlink(path)
    except OSError:
        pass


def keep_alive(connection):
    """Have a TCP connection probed while it is silent. A Unix socket has no
    host that can go away without closing it."""
    if connection.family not in (socket.AF_INET, socket.AF_INET6):
        return
    try:
        connection.setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
        # the idle time has one name on Linux and another on macOS
        idle = getattr(socket, "TCP_KEEPIDLE", getattr(socket, "TCP_KEEPALIVE", None))
        if idle is not None:
            connection.setsockopt(socket.IPPROTO_TCP, idle, KEEPALIVE_IDLE)
        if hasattr(socket, "TCP_KEEPINTVL"):
            connection.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPINTVL, KEEPALIVE_INTERVAL)
        if hasattr(socket, "TCP_KEEPCNT"):
            connection.setsockopt(socket.IPPROTO_TCP, socket.TCP_KEEPCNT, KEEPALIVE_COUNT)
    except OSError:
        pass  # the probes are a help, not a condition


def serve_listening(listener, handler_reference, concurrency=1, hello_timeout=HELLO_TIMEOUT):
    """Serve the gateways that connect, one at a time, until the worker is
    stopped: by a signal, or by a stop frame. Returns the exit status.

    A connection that ends is not the end of the worker: the gateway may be
    the one that restarted. What was in flight on it is given up, and the
    next connection is waited for. The handler is loaded, and init_context
    run, when the first gateway says hello, so that it sees the progress."""
    worker = Worker(handler_reference, 0, concurrency)
    control = Control()
    signal.signal(signal.SIGTERM, control.stop)
    signal.signal(signal.SIGINT, control.stop)
    _handles(signal.SIGTERM, signal.SIGINT)
    loaded = False
    try:
        while True:
            with control:
                connection, _ = listener.accept()
            # from here to the next wait a signal is noted: nothing of a
            # connection is left half made
            keep_alive(connection)
            channel = Channel(connection)
            if control.stopping:
                channel.close()
                break
            # What connected has a while to say hello: the worker serves
            # one connection at a time, and a peer that says nothing would
            # keep the gateway waiting behind it.
            connection.settimeout(hello_timeout)
            try:
                with control:
                    header, _ = channel.read_frame()
                connection.settimeout(None)
            except (EOFError, OSError, protocol.ProtocolError) as error:
                # whatever connected, it is not a gateway: the worker stays
                worker.logger.error("No hello from the gateway: %s", _describe(error))
                channel.close()
                continue
            refusal = worker.check_hello(header)
            if refusal:
                try:
                    channel.send(refusal)
                except OSError:
                    pass
                channel.close()
                continue
            channel.max_frame = worker.max_frame

            def report(header, channel=channel):
                try:
                    channel.send(header)
                except OSError:
                    pass  # the gateway left while the handler loads: the next one is told

            if not loaded:
                try:
                    with control:  # the code of the function: a signal ends it
                        worker.init_context = worker.load(report)
                except Stopped:
                    raise
                except BaseException as error:  # the worker cannot serve
                    report(worker.fatal(error))
                    return EXIT_INIT_FAILED
                loaded = True

            if not inspect.iscoroutinefunction(worker.handler) and worker.concurrency == 1:
                server = BlockingServer(worker, channel, control)
                try:
                    status = server.serve(worker.init_context)
                except OSError:
                    status = EXIT_OK  # the gateway is gone, in the middle of a frame
                finally:
                    channel.close()
                if status == EXIT_INIT_FAILED:
                    return status
                if server.stopped:
                    return EXIT_OK
                continue
            # an event loop for the life of the worker: what init_context
            # made on it serves every connection
            return asyncio.run(_serve_listening_async(listener, worker, connection, channel.buffered(), hello_timeout))
    except Stopped:
        pass
    return EXIT_OK


async def _serve_listening_async(listener, worker, connection, ahead, hello_timeout=HELLO_TIMEOUT):
    loop = asyncio.get_running_loop()
    stopping = loop.create_future()

    def stop():
        if not stopping.done():
            stopping.set_result(None)

    loop.add_signal_handler(signal.SIGTERM, stop)
    loop.add_signal_handler(signal.SIGINT, stop)
    _handles(signal.SIGTERM, signal.SIGINT)
    listener.setblocking(False)
    greeted = True
    while True:
        reader, writer = await asyncio.open_connection(sock=connection, limit=worker.max_frame)
        if ahead:
            reader.feed_data(ahead)
            ahead = b""
        server = AsyncServer(worker)
        try:
            status = await server.serve(
                reader, writer, worker.init_context, greeted=greeted, stopping=stopping, hello_timeout=hello_timeout
            )
        except OSError:
            # The gateway left, while init_context ran or in the middle of a
            # frame. That is the end of its connection and not of the
            # worker: what was loaded stays, for the gateway that comes next.
            status = EXIT_OK
        finally:
            server.abandon()
            writer.close()
        if status == EXIT_INIT_FAILED:
            return status
        if stopping.done() or server.stopped:
            return EXIT_OK
        accepting = asyncio.ensure_future(loop.sock_accept(listener))
        await asyncio.wait({accepting, stopping}, return_when=asyncio.FIRST_COMPLETED)
        if not accepting.done():
            accepting.cancel()
            return EXIT_OK
        connection, _ = accepting.result()
        keep_alive(connection)
        greeted = False


def main(argv=None):
    parser = argparse.ArgumentParser(prog="dhserverless.worker", description=__doc__.splitlines()[0])
    parser.add_argument("--handler", required=True, help="module:function")
    parser.add_argument("--fd", type=int, default=3, help="file descriptor of the connection to the gateway")
    parser.add_argument(
        "--listen",
        metavar="ADDRESS",
        help="unix:///path or tcp://host:port to listen on for the gateway, in place of --fd: "
        "for a worker that the gateway does not start",
    )
    parser.add_argument(
        "--socket-mode",
        metavar="MODE",
        type=lambda text: int(text, 8),
        help="permissions of the Unix socket of --listen, in octal, as 660: by default those the umask leaves, "
        "which let only the user of the worker connect",
    )
    parser.add_argument(
        "--hello-timeout",
        metavar="SECONDS",
        type=float,
        default=HELLO_TIMEOUT,
        help="with --listen: how long what connected has to say hello before the connection is closed",
    )
    parser.add_argument(
        "--preload",
        action="store_true",
        help="with --listen: load the function once, and fork a worker for each connection of the gateway",
    )
    parser.add_argument(
        "--report-fd",
        metavar="FD",
        type=int,
        help="with --preload: a file descriptor on which the process says which workers it forked and how each "
        "ended, for the gateway that started it",
    )
    parser.add_argument("--worker-id", type=int, default=0)
    parser.add_argument("--concurrency", type=int, default=1, help="events handled at the same time")
    arguments = parser.parse_args(argv)
    if arguments.preload and not arguments.listen:
        parser.error("--preload needs --listen: the workers are forked for the connections of the gateway")
    if arguments.report_fd is not None and not arguments.preload:
        parser.error("--report-fd needs --preload: only a process that forks workers has something to report")

    # the home directory holds the handler, as the current directory does
    if "" not in sys.path:
        sys.path.insert(0, "")
    if arguments.listen:
        try:
            listener, path, made = open_listener(arguments.listen, arguments.socket_mode)
        except (ValueError, OSError) as error:
            sys.stderr.write("dhserverless.worker: cannot listen on %s: %s\n" % (arguments.listen, error))
            leave(EXIT_PROTOCOL)
        logger = Logger(worker_id="0")
        if arguments.preload:
            logger.info("Loading the function for its workers, which are asked for on %s", arguments.listen)
        else:
            logger.info("Worker listening on %s", arguments.listen)
        if path is None and not is_loopback(arguments.listen[len("tcp://") :].rpartition(":")[0]):
            # the protocol has no authentication: whoever reaches the port
            # can send events to the function
            logger.warn(
                "The worker listens on %s, which is reached from outside its pod: the worker protocol is not "
                "authenticated and not encrypted. Listen on a loopback address or on a Unix socket",
                arguments.listen,
            )
        try:
            if arguments.preload:
                if arguments.report_fd is not None:
                    # for the gateway, and for nothing the function starts
                    os.set_inheritable(arguments.report_fd, False)
                status = serve_preloading(
                    listener, arguments.handler, arguments.concurrency, arguments.hello_timeout, arguments.report_fd
                )
            else:
                status = serve_listening(listener, arguments.handler, arguments.concurrency, arguments.hello_timeout)
        finally:
            listener.close()
            if path:
                remove_socket(path, made)
        leave(status)

    # the gateway decides when the worker stops: an interrupt of the terminal's
    # process group must not kill it before in-flight events are answered
    signal.signal(signal.SIGINT, signal.SIG_IGN)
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
