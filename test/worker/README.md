<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Worker conformance

The suite of this directory checks a worker against the
[worker protocol](../../docs/spec/worker-protocol.md). It does what the gateway does, frame
by frame: it says `hello`, sends events, cancels, drains, stops, closes the connection,
and sends what a gateway must never send. Each check is named after the section of the
specification it comes from. The suite shares no code with the gateway: its codec is its
own, so that a mistake of the gateway is not taken for the protocol.

```bash
make test                                   # with the rest of the tests
go test ./test/worker/ -v -run TestConformance
```

By default it runs against the two workers of this repository, each in the two modes of
the protocol, and each with one event at a time and with four:

| Worker | What it is |
|---|---|
| `dhserverless` ([py/dhserverless](../../py/dhserverless)) | the reference worker, in Python, with [conformance.py](conformance.py) as its function |
| [sampleworker](sampleworker/worker.go) | a second implementation, in Go, written from the specification alone with the standard library: a few hundred lines, to read when writing a third |

## Testing another worker

```bash
# a worker the gateway starts: the command, as a JSON array. The suite starts it
# for each check with the connection as file descriptor 3.
DH_WORKER_COMMAND='["/app/worker", "--flag"]' go test ./test/worker/ -v

# a worker that listens: the suite connects to it, one connection after another
DH_WORKER_ADDRESS=unix:///run/worker.sock go test ./test/worker/ -v
DH_WORKER_ADDRESS=tcp://127.0.0.1:7000 go test ./test/worker/ -v
```

`DH_WORKER_OUTPUT=1` shows what the workers the suite starts write to their output.

The worker under test runs the **conformance function**: what it answers depends on the
`path` of the event.

| `path` | Answer |
|---|---|
| `/echo` | a `response` with status 200, the body of the event as it came, the `content_type` of the event (`application/octet-stream` when it has none) and the header `X-Conformance: echo` |
| `/status` | a `response` with the status in `fields.code`, the header `X-Code` with the same number, and the body `status` |
| `/stream` | `fields.count` chunks, the *i*-th with the body `chunk-<i>` and a line feed, counted from 0, then `end`. The first chunk carries status 200, `content_type` `text/plain` and the header `X-Conformance: stream`. With a count of 0: one chunk with an empty body, then `end` |
| `/fail` | an `error` whose `message` contains `conformance failure` |
| `/sleep` | waits `fields.ms` milliseconds, then a `response` with the body `slept`. A worker that can cancel answers a cancelled one with an `error` at once |
| `/big` | a `response` whose body is `fields.n` bytes; an `error` when that does not fit the frame the gateway announced |
| any other | a `response` with `content_type` `application/json` that says what the worker was given: `id`, `kind`, `name`, `method`, `path`, `url`, `headers`, `fields`, `content_type`, `ts`, `has_body`, `body_length` (bytes), `trace_id` (of `traceparent`; empty without one) |

## What is checked

| Section | Check |
|---|---|
| 2 | the frames of the [test vectors](../../docs/spec/worker-protocol-vectors.json), sent byte for byte; bodies of every byte value, of megabytes, and empty; members and frame types the worker does not know; an answer over the announced limit becomes an `error` for its event and leaves the connection intact |
| 3 | nothing before `hello`; `ready` with the version, a concurrency of at least 1 and a pid; answers in any order within the concurrency; `drain` and `stop`, and the end of the connection; a first frame that is not `hello` is not served |
| 4 | every member of an event, a body that is absent or empty, an `id` of any text, three hundred events each answered once; a cancelled event still gets its last frame |
| 5 | status and headers of a response; a stream, and an empty one; an error, after which the worker goes on |
| 6 | a `hello` of another version is not answered with `ready` |
| 7 | a malformed frame costs the connection; a managed worker exits with a status that is not 0 |
| 8 | a worker that listens serves one gateway after another, is still there after a malformed frame or a gateway of another version, and does not answer on a new connection an event of the one before; a gateway that leaves before `ready` does not end it; a peer that says nothing does not keep the next gateway waiting (the suite allows 10 seconds) |

Not checked, because the suite cannot see it from the connection: what a worker does with
`traceparent` beyond reading it, its logs, and how it is stopped by its own platform.
