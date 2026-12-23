<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Behaviour tests of the Python handler API

These tests pin down what a user function sees and what a client gets back: the content
of `event` and `context`, how return values become responses, how failures are reported,
how a job ends. The expected results are the golden files of `testdata/golden/`.

The golden files were **recorded from the Nuclio-based processor** that the gateway
replaced, so that a function written for it keeps working. Two records were then changed
by hand, where the gateway deliberately does something else (below). The processor is no
longer in this repository; its last commit is `c5132a0`.

## Run

From the repository root:

    go test ./test/behaviour/

The tests build the gateway and run the functions in `functions/` with the interpreter
found by the harness: `DH_TEST_PYTHON`, else `venv/bin/python` or `.venv/bin/python` of
the repository, else `python3`. Nothing has to be installed in it.

`DH_TEST_BINARY` selects an existing executable instead of building one.

| Flag | Meaning |
|---|---|
| `-update` | record what the gateway does now as the golden files. For a new case, or for a change of behaviour that was decided: read the diff it produces before committing it. |

## What is covered

| Test | Cases |
|---|---|
| `TestHTTP` | return values (`str`, `bytes`, `dict`, `list`, tuple, `None`, `int`, `Response` in four forms), an unknown path, an exception, the content of `context`, the content of `event` for GET, POST (text, binary, JSON in six forms), PUT and DELETE |
| `TestHTTPAsyncHandler` | an `async def` handler |
| `TestHTTPBusy` | a request that arrives while the only worker is busy longer than the wait for a worker |
| `TestJob` | a job that returns, returns nothing, raises, returns status 500, returns status 201, and one whose `init_context` fails |

Responses are compared on status, content type, `X-Test-*` headers and body; JSON bodies
are compared as values. For error texts only the status is compared, and for a job only
whether its exit code is zero.

## What the recording shows

Facts that differ from what a first reading suggests:

- `event.body` is decoded from JSON only when the content type is exactly
  `application/json` and the body parses. The result is any JSON value, a string included.
  With `application/json; charset=utf-8`, with an invalid body or with an empty body it
  stays `bytes`. A GET without a body gives `None`.
- Header names reach the handler in canonical form (`X-Test-Two`).
- `event` has `get_header()` but no `get_field()`; `event.fields` is a dictionary.
- The logger has `debug`, `info`, `warn`, `error` and their `*_with` forms.
- `context.worker_id` is a string (`"0"`).
- A returned `bytes` value is sent with content type `text/plain`. `None` and numbers are
  sent as their `str()`.
- A request rejected because no worker is free gets status 503 with an empty body.
- A job fails when the handler raises, when it returns a status outside 2xx and when
  `init_context` fails.

## Where the gateway differs from the processor

| Case | The processor did | The gateway does | Why |
|---|---|---|---|
| `return-list` | 200 `text/plain`, body `1`: its wrapper took a list for a batch of responses and sent the first element | 200 `application/json`, the list encoded | The earlier result was an accident of batching, which HTTP does not use. |
| job `status-201` | failure: every status other than 200 failed the job | success: only a status outside 2xx fails the job | 201 and 204 are successes. |

These two are the records that were changed by hand in the golden files.
