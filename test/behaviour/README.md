<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Behaviour tests of the Python handler API

These tests pin down what a user function sees and what a client gets back: the content
of `event` and `context`, how return values become responses, how failures are reported,
how a job ends. The expected results are **golden files recorded from today's processor**
(`testdata/golden/`). The gateway has to reproduce them, apart from the
deliberate differences listed below.

## Run

From this directory:

    go test ./...

The tests build the processor without cgo and run the functions in `functions/` with the
interpreter found by the harness: `DH_TEST_PYTHON`, else `INTEGRATION_PYTHON`, else
`venv/bin/python` or `.venv/bin/python` of the repository, else `python3`. The
interpreter needs the packages of the processor's Python wrapper, in the versions of the
released image:

    python3 -m venv venv && venv/bin/pip install nuclio-sdk==0.5.15 msgpack

`DH_TEST_BINARY` selects an existing executable instead of building one.

| Flag | Meaning |
|---|---|
| `-target=processor` | today's processor (default) |
| `-target=gateway` | the serverless gateway (`cmd/dhgateway`) of the [design](../../docs/design/serverless-gateway.md); it needs only a Python interpreter, nothing installed |
| `-update` | record the golden files again; only with `-target=processor` |

## What is covered

| Test | Cases |
|---|---|
| `TestHTTP` | return values (`str`, `bytes`, `dict`, `list`, tuple, `None`, `int`, `Response` in four forms), an unknown path, an exception, the content of `context`, the content of `event` for GET, POST (text, binary, JSON in six forms), PUT and DELETE |
| `TestHTTPAsyncHandler` | an `async def` handler |
| `TestHTTPBusy` | a request that arrives while the only worker is busy longer than the wait for a worker |
| `TestJob` | a job that returns, returns nothing, raises, returns status 500, returns status 201, and one whose `init_context` fails |

Responses are compared on status, content type, `X-Test-*` headers and body; JSON bodies
are compared as values. For error texts only the status is compared.

## What the recording shows

Facts that differ from what the documentation or a first reading suggests:

- `event.body` is decoded from JSON only when the content type is exactly
  `application/json` and the body parses. The result is any JSON value, a string included.
  With `application/json; charset=utf-8`, with an invalid body or with an empty body it
  stays `bytes`. A GET without a body gives `None`.
- Header names reach the handler in canonical form (`X-Test-Two`).
- `event` has `get_header()` but no `get_field()`; `event.fields` is a dictionary.
- The logger has `debug`, `info`, `warn`, `error` and their `*_with` forms; there is no
  `warning`.
- `context.worker_id` is a string (`"0"`).
- A returned `bytes` value is sent with content type `text/plain`. `None` and numbers are
  sent as their `str()`.
- A request rejected because no worker is free gets status 503 with an empty body.
- A job fails when the handler raises (exit 1), when it returns any status other than 200
  (exit 1) and when `init_context` fails (exit 2).

## Deliberate differences of the gateway

| Case | Today's processor | Gateway | Why |
|---|---|---|---|
| `return-list` | 200 `text/plain`, body `1`: the wrapper takes a list for a batch of responses and the first element is sent | 200 `application/json`, the list encoded | The current result is an accident of batching, which HTTP does not use. |
| job `status-201` | failure: every status other than 200 fails the job | success: only a status outside 2xx fails the job | 201 and 204 are successes. |

They are encoded in `gatewayHTTPDifferences` and `gatewayJobSucceeds` in
[behaviour_test.go](behaviour_test.go). A new difference needs an entry there and a row
here.
