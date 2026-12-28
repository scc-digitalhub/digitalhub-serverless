<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Worker protocol, version 1

The worker protocol is how `dhgateway` drives a process that holds user logic and does not
serve a network protocol of its own. The gateway sends events; the worker answers them.
`dhserverless` (Python) is the reference worker. Any executable that follows this document
can be used as a `worker` workload.

Design context: [serverless-gateway.md](../design/serverless-gateway.md), section
6.6.1. Jobs do not use this protocol (section 6.6.5).

Test vectors: [worker-protocol-vectors.json](worker-protocol-vectors.json). A worker is
checked against this document with the conformance suite of
[test/worker](../../test/worker/README.md), which also has a second implementation, in Go,
to read next to the reference one.

## 1. Connection

One connection carries frames in both directions.

| Mode | Transport |
|---|---|
| Managed | The gateway starts the worker with one end of a `socketpair(AF_UNIX, SOCK_STREAM)` as file descriptor 3. |
| External | The worker listens on a Unix socket or a TCP address; the gateway connects. |

The gateway opens one connection per worker process. Standard output and standard error
of the worker are not part of the protocol: the worker logs there.

The frames and their sequence are the same in the two modes. What differs is whose the
worker is, and so what the end of a connection means: section 8.

The protocol has no authentication and no encryption. An external worker listens on a
Unix socket or on a loopback address, where only the gateway of its pod reaches it; the
gateway refuses any other address unless its configuration allows it.

## 2. Frame

```
+-------------------+-----------------+----------------------+------------------+
| header length (4) | body length (4) | header               | body             |
+-------------------+-----------------+----------------------+------------------+
  unsigned, big-endian                  JSON object, UTF-8     raw bytes
```

- Both lengths are unsigned 32-bit integers in network byte order.
- The header is one JSON object. Its `t` member is the frame type. Members a receiver
  does not know are ignored; this is how the protocol grows without a new version.
- The body is the payload as it is: never base64, never re-encoded. A frame type without
  a payload has body length 0.
- Limits: header at most 1 MiB; header plus body at most 64 MiB by default. The gateway
  announces its limit in `hello` (`max_frame`), and a body may be at most that limit less
  1 MiB. Neither side sends a larger frame: the gateway refuses the event, the worker
  answers the event with `error`. A receiver that gets a larger frame all the same closes
  the connection.
- The JSON text of a header is not canonical. Two encodings of the same object are the
  same frame.

Example, a `hello` frame (33 bytes of header, no body):

```
00 00 00 21  00 00 00 00  {"t":"hello","v":1,"worker_id":0}
```

## 3. Sequence

```
gateway                                   worker
   | ---- hello ---------------------------> |
   | <--- status (importing) --------------- |   optional, any number
   | <--- status (init_context) ------------ |
   | <--- ready ----------------------------- |   or fatal, then the worker exits
   | ---- event (id 1) ---------------------> |
   | ---- event (id 2) ---------------------> |   only if the worker allows concurrency
   | <--- response (id 2) ------------------- |   answers may come in any order
   | <--- chunk (id 1) ---------------------- |
   | <--- chunk (id 1) ---------------------- |
   | <--- end (id 1) ------------------------ |
   | ---- drain ----------------------------> |   no new events after this
   | ---- stop -----------------------------> |
   |              connection closed           |
```

1. The gateway sends `hello` first.
2. The worker initialises (in Python: imports the handler module and runs `init_context`),
   then sends `ready`. If initialisation fails it sends `fatal` and exits with a non-zero
   status.
3. The gateway sends `event` frames. It never has more than the `concurrency` announced in
   `ready` unanswered on one connection.
4. For each event the worker sends exactly one of: a `response`; one or more `chunk`
   frames followed by `end`; an `error`. Frames of different events may interleave.
5. `drain` announces that no more events follow. `stop` asks the worker to exit. End of
   stream from the gateway means the same as `stop` with no deadline for a managed
   worker; an external one goes back to waiting for a connection (section 8).

The worker sends nothing before `hello`.

## 4. Frames from the gateway

### `hello`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"hello"` | |
| `v` | integer | protocol version of the gateway: `1` |
| `worker_id` | integer | index of this worker in the pool, from 0 |
| `max_frame` | integer | largest frame, header plus body, either side may send; 64 MiB when absent |

### `event`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"event"` | |
| `id` | string | identifies the event on this connection; echoed in the answer |
| `kind` | string | interface kind: `http`, `openinference`, `extproc`, `websocket`, `rtsp`, `mjpeg` |
| `name` | string | interface name from the configuration |
| `method` | string | HTTP method; empty when the interface has none |
| `path` | string | request path; empty when the interface has none |
| `url` | string | request URL as received; may be empty |
| `headers` | object of strings | one value per name; repeated headers joined with `", "` |
| `fields` | object | query parameters and interface-specific attributes; values are JSON scalars |
| `content_type` | string | content type of the body, as received; may be empty |
| `ts` | number | event time, milliseconds since the Unix epoch |
| `traceparent` | string | W3C trace context of the gateway's span; absent when tracing is off |
| `has_body` | boolean | `false` when the request had no body at all, which a worker may present differently from an empty body |

Body: the event payload.

### `cancel`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"cancel"` | |
| `id` | string | the event the client is no longer waiting for |

Best effort. The worker may stop the work. It still sends the last frame of the event
(`response`, `end` or `error`), now or when the work ends: the gateway discards it, but
counts the event against the worker's `concurrency` until it arrives. A worker that
cannot cancel ignores the frame and answers as usual.

A call may end while its `event` is still being written: its client left, or its
deadline passed, before a busy worker had read the frame. The gateway does not hold the
call for it, and does not cut the frame: it writes the rest behind the call, and sends
`cancel` for the event right after. The worker gets the event whole, and may get it when
nobody waits for the answer any more. The other events on the connection are not
affected.

### `drain`

`{"t": "drain"}`. No `event` follows. The worker finishes what is in flight.

### `stop`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"stop"` | |
| `deadline_ms` | integer | time the worker has to exit; `0` means at once |

The gateway sends SIGKILL to a managed worker that outlives the deadline.

## 5. Frames from the worker

### `status`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"status"` | |
| `stage` | string | what the worker is doing before `ready`: `importing`, `init_context`, or any other text |

Optional. Shown in the readiness detail of the gateway.

### `ready`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"ready"` | |
| `v` | integer | protocol version of the worker: `1` |
| `pid` | integer | process id, for logs |
| `concurrency` | integer | events the worker accepts unanswered at the same time, at least 1 |

Sent once, only when the worker can answer events.

### `response`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"response"` | |
| `id` | string | the event answered |
| `status` | integer | status code; default `200` |
| `content_type` | string | default `text/plain` |
| `headers` | object of strings | default empty |

Body: the response payload.

### `chunk` and `end`

`chunk` carries one piece of a streamed response in its body. The first `chunk` of an
event carries `status`, `content_type` and `headers` as `response` does; later ones carry
only `t` and `id`. `{"t": "end", "id": …}` closes the stream. An `error` after the first
`chunk` aborts the stream: the gateway cuts the client connection.

The protocol has no flow control for one event: what holds a worker back is the
connection, which all its events share. So how fast a stream is written depends on how
many events the worker takes at a time.

- **One event at a time** (`concurrency` 1). The stream has the connection to itself.
  The gateway reads a chunk when its client has taken the one before, and the worker's
  writes wait meanwhile: the stream is paced by whoever reads it, however slowly, and
  nothing of it is held in memory.
- **Several events at a time.** The gateway never stops reading the connection for one
  stream: the answers of the other events would wait behind it. Chunks that their
  reader has not taken wait in the gateway, in a queue of their stream, of at most 8 MiB.
  A stream whose reader falls further behind is ended: the gateway cuts the connection
  of its client at once, also when that client reads nothing, sends `cancel` for the
  event, and discards the rest. A worker that
  streams to slow readers either takes one event at a time, or stops when it is
  cancelled.

### `error`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"error"` | |
| `id` | string | the event that failed |
| `message` | string | one line |
| `traceback` | string | optional detail |

The user code failed. The gateway answers the client with status 500, content type
`text/plain` and a body made of the message and the traceback.

### `fatal`

| Member | Type | Meaning |
|---|---|---|
| `t` | `"fatal"` | |
| `message` | string | one line |
| `traceback` | string | optional detail |

Initialisation failed. The worker exits after sending it.

## 6. Versions

The gateway announces its version in `hello`, the worker its own in `ready`. Version 1
workers and gateways accept only version 1: on a mismatch the gateway closes the
connection and reports the worker as failed. A worker that gets a `hello` of a version it
does not speak does not send `ready`: it sends `fatal`, or closes the connection.
Additions that an old peer can ignore (new header members, new `status` stages) do not
change the version.

## 7. Failure rules

| Situation | Gateway | Worker |
|---|---|---|
| Malformed frame, or a frame over the limits | closes the connection; the worker is failed | closes the connection and exits |
| Unknown frame type | ignores it | ignores it |
| Answer for an unknown or already answered `id` | discards it | – |
| Connection closed while events are unanswered | those calls fail as "workload unreachable" (HTTP 502) | exits |
| Worker exits | restarts it according to the workload's `restart` setting | – |
| The worker takes nothing of a frame for the stall timeout: 20 seconds, unless the gateway is configured otherwise (`workload.stallTimeout`, where 0 is never) | gives the worker up, as when its connection closed: a managed worker is ended and restarted, an external one is connected to again | – |

A worker that is slow to read is not one that takes nothing: while a frame makes any
progress it is waited for. Calls that wait to write behind that frame stop waiting at
their own deadlines.

A worker that takes several events at a time has to keep reading while it works. One
that runs blocking code where it should read, as an `async` function that blocks its
event loop does, takes nothing for as long as that code runs, and cannot be told from a
frozen one: when that lasts longer than the stall timeout and an event waits to be
written to it, it is given up. Such a worker reads on a thread of its own, or the
gateway is given a stall timeout above what the code takes.

A worker exits with status 0 after `stop` or end of stream, and non-zero after `fatal`.
For an external worker, "exits" in the table above reads "closes the connection": see
below.

## 8. External workers

An external worker is a process that someone else starts and stops: another container of
the pod, typically. It listens, and the gateway connects to it. Its life is not the
gateway's, and neither side ends with the other.

**The worker**

- listens on the address it is given, and serves one connection at a time. The next
  gateway is accepted when the connection of the one before has ended.
- answers each `hello` with `ready`. It initialises once, at the first `hello` or before
  it, and is ready at once for the connections that follow. `status` frames are as
  optional as in the managed mode.
- when a connection ends, gives up what was in flight on it and waits for the next. An
  event of the connection that ended is never answered on another one: a gateway that
  restarted may use the same `id`s again.
- closes a connection on which it gets a malformed frame, or anything that is not a
  `hello` first, and goes on listening: whatever connected was not a gateway.
- gives what connected a few seconds to say `hello`, and closes the connection when
  they pass: it serves one connection at a time, and a peer that says nothing would keep
  the gateway waiting behind it. `dhserverless` waits 5 seconds (`--hello-timeout`).
- has its TCP connections probed while they are silent (`SO_KEEPALIVE`, with probes
  after seconds and not after hours): a gateway whose host is gone closes nothing, and
  would be waited for without end. `dhserverless` probes after 10 seconds of silence,
  every 5 seconds, 3 times.
- is not ended by a gateway that leaves at any moment, while the function initialises
  included: it finishes initialising, and is ready for the gateway that comes next.
- exits when whoever runs it stops it. `dhserverless` finishes the event it is handling
  and then exits on SIGTERM, with status 0; when it waits, for a connection, a `hello`
  or an event, it exits at once. An event that arrived together with the signal is
  answered first. A `stop` frame is honoured as in the managed mode, but the gateway
  does not send one to a worker it did not start.
- exits with a non-zero status when it cannot initialise, after `fatal`.
- on a Unix socket: removes at its start what a worker before it left at the path, if
  that is a socket, and nothing else; removes at its end the socket it made, and not
  one that a worker which replaced it has made there since. The socket has the
  permissions the worker's umask leaves, so the gateway runs as the same user, or the
  worker is given a mode for it (`--socket-mode 660` with `dhserverless`).

**The gateway**

- connects, and tries again every second until the worker is there: it may have started
  first. The time it waits at its own start is bounded by `initTimeout`.
- sends `hello` with `worker_id` 0 and takes the `concurrency` of each `ready` as it
  comes: it may differ after a restart of the worker.
- when the connection is lost, fails the calls in flight as "workload unreachable"
  (HTTP 502), reports itself not ready, and connects again, at once and then every
  second, for as long as it takes. It stays live: that the worker is away is not a
  reason to restart the gateway.
- does not hold a call for a worker that is slow to read, and gives up a worker that
  takes nothing for the stall timeout (sections 4 and 7); it then closes the connection and
  connects again.
- has its TCP connection probed while it is silent, as the worker does.
- when it stops, sends `drain` and closes the connection, without waiting for a worker
  that does not read. It does not send `stop`.

A worker with `concurrency` above 1 that runs plain, blocking code has a limit of its
own to know: an event left running by a connection that ended keeps its thread until it
returns, while the next `ready` announces the full concurrency again. `dhserverless`
does this for plain functions; the events of the next gateway then wait for a thread.

The reference worker listens with
`python -m dhserverless.worker --handler module:function --listen unix:///run/worker.sock`
(or `tcp://127.0.0.1:7000`), in place of `--fd`.

## 9. What a Python function sees

`dhserverless` maps frames to the handler API as existing functions expect it; the rules
were recorded from the processor the gateway replaced and are kept in
[test/behaviour](../../test/behaviour/README.md).

- `event.body` is `bytes`; `None` when `has_body` is false. When `content_type` is exactly
  `application/json` and the body parses, it is the decoded JSON value.
- Return values: `str` → 200 `text/plain`; `dict` or `list` → 200 `application/json`;
  `(status, body)`; a `Response` object; any other value → its `str()`, `text/plain`.
  A generator becomes `chunk` frames.
- An exception becomes an `error` frame.
