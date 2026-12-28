# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Job: runs a handler once, to completion.

    python -m dhserverless.job --handler module:function

The process is the job: there is no connection to the gateway. The exit status
says how it went.

    0  the handler returned
    1  the handler raised, or returned a status outside 2xx
    2  the handler could not be imported, or init_context failed

The optional input of the job is the content of the file named by the
DH_JOB_INPUT environment variable; the handler finds it in event.body.
"""

import argparse
import asyncio
import inspect
import os
import signal
import sys
import traceback
import uuid

from dhserverless import convert, loader
from dhserverless.types import Context, Event, Logger, TriggerInfo, current_trace

EXIT_OK = 0
EXIT_FAILED = 1
EXIT_INIT_FAILED = 2


class Terminated(BaseException):
    """Raised in the main thread on SIGTERM, so that finally blocks run."""


def _on_sigterm(signum, frame):
    raise Terminated("the job was asked to stop")


def _read_input():
    path = os.environ.get("DH_JOB_INPUT")
    if not path:
        return b""
    with open(path, "rb") as source:
        return source.read()


class _Loop(object):
    """The one event loop of the job, made when something has to be awaited.

    init_context and the handler share it: what an async init_context creates
    on its loop, a session or a queue, still works in the handler, as it does
    in a service."""

    def __init__(self):
        self._loop = None

    def run(self, awaitable):
        if self._loop is None:
            self._loop = asyncio.new_event_loop()
            asyncio.set_event_loop(self._loop)
        task = asyncio.ensure_future(awaitable, loop=self._loop)
        try:
            return self._loop.run_until_complete(task)
        except BaseException:
            # The loop was stopped from outside, by SIGTERM, while the task was
            # waiting. Cancel the task and let it unwind on a running loop, so
            # that its finally blocks run and may await.
            self._unwind([task])
            raise

    def _unwind(self, tasks):
        """Cancel tasks and run the loop until they are done."""
        pending = [task for task in tasks if not task.done()]
        if not pending:
            return
        for task in pending:
            task.cancel()
        try:
            self._loop.run_until_complete(asyncio.gather(*pending, return_exceptions=True))
        except BaseException:
            # stopped again while unwinding: nothing more can be done for them
            pass

    def drain(self, items):
        """Iterate a generator, plain or async, to its end."""
        if inspect.isasyncgen(items):
            async def consume():
                async for _ in items:
                    pass

            self.run(consume())
        else:
            for _ in items:
                pass

    def close(self):
        if self._loop is not None:
            try:
                # what the function left running ends as it does under asyncio.run
                self._unwind(asyncio.all_tasks(self._loop))
                self._loop.run_until_complete(self._loop.shutdown_asyncgens())
            except BaseException:
                pass  # stopped while closing
            finally:
                asyncio.set_event_loop(None)
                self._loop.close()


def run(handler_reference):
    """Run the job and return its exit status."""
    loop = _Loop()
    try:
        return _run(handler_reference, loop)
    finally:
        loop.close()


def _run(handler_reference, loop):
    logger = Logger()
    current_trace.set(loader.parse_traceparent(os.environ.get("TRACEPARENT")))
    trigger = TriggerInfo("job", os.environ.get("DH_INTERFACE_NAME", "job"))
    try:
        handler, init_context = loader.load_handler(handler_reference)
        context = Context(logger, 0, trigger)
        if init_context is not None:
            result = init_context(context)
            if inspect.isawaitable(result):
                loop.run(result)
        # a job has one process and no fork: what the function sets up for
        # each of its workers is set up for this one
        after_fork = loader.load_hook(handler_reference, "after_fork")
        if after_fork is not None:
            result = after_fork(context)
            if inspect.isawaitable(result):
                loop.run(result)
        body = _read_input()
    except Terminated:
        logger.error("Stopped during initialisation")
        return 128 + signal.SIGTERM
    except BaseException as error:  # SystemExit included: the job cannot start
        logger.error("Initialisation failed: %s: %s\n%s", type(error).__name__, error, traceback.format_exc())
        return EXIT_INIT_FAILED

    event = Event(body=body, content_type="", trigger=trigger, _id=str(uuid.uuid4()), method="", path="", size=len(body))
    try:
        output = handler(context, event)
        if inspect.isawaitable(output):
            output = loop.run(output)
        if convert.is_stream(output):
            # a job has nobody to send a stream to: run it to the end
            loop.drain(output.body if isinstance(output, context.Response) else output)
            return EXIT_OK
        status = convert.to_response(output)[0]
    except Terminated:
        logger.error("Stopped while the handler was running")
        return 128 + signal.SIGTERM
    except Exception as error:
        logger.error("Handler failed: %s: %s\n%s", type(error).__name__, error, traceback.format_exc())
        return EXIT_FAILED
    if not 200 <= status < 300:
        logger.error("Handler returned status %d", status)
        return EXIT_FAILED
    return EXIT_OK


def main(argv=None):
    parser = argparse.ArgumentParser(prog="dhserverless.job", description=__doc__.splitlines()[0])
    parser.add_argument("--handler", required=True, help="module:function")
    arguments = parser.parse_args(argv)
    signal.signal(signal.SIGTERM, _on_sigterm)
    if "" not in sys.path:
        sys.path.insert(0, "")
    status = run(arguments.handler)
    sys.stdout.flush()
    sys.stderr.flush()
    sys.exit(status)


if __name__ == "__main__":
    main()
