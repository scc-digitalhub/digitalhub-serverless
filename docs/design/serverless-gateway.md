<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Design: serverless gateway

| | |
|---|---|
| Status | Phases 0 to 8 of the plan (section 9) are implemented: the gateway has replaced the Nuclio-based processor in this repository, relays to servers that already speak a protocol (`http`, `openai`, `openinference`, `extproc`, `websocket`), runs workers that are not Python or not its own, and can fork the workers of a Python function from one process that loaded it. Nothing has been run under Core yet. |
| Scope | `digitalhub-serverless`: gateway, Python worker, images |
| Changes elsewhere | DigitalHub Core runners, launcher script and handler templates are aligned to the new contract (sections 4 and 8) |

**Reading this document after phase 4.** It was written before the work and is kept as
the record of the design. "Today", "today's processor" and "as today" mean the
Nuclio-based processor that the gateway replaced; section 3 describes it. Its code is no
longer in this repository: the last commit that has it is `c5132a0`, and the files of it
named below are to be read there. The user-facing reference is the
[README](../../README.md).

## 1. Summary

The processor in this repository is built on the Nuclio framework. This document proposes
to replace it with a small Go **gateway** that sits in front of an executable
**workload**:

- The gateway implements a set of **interfaces**: `job`, `http`, `openai`,
  `openinference`, `extproc`, `websocket`, `rtsp`, `mjpeg` (with sinks). Apart from
  `openai`, these are today's triggers.
- The workload is whatever runs the user logic. It is reached in one of these ways:
  1. the **worker protocol**: a child process started by the gateway and driven over a
     socket. A Python function is a workload of this kind, served by a lightweight Python
     worker shipped with the gateway;
  2. **pass-through**: the workload already speaks the interface's protocol (HTTP, OpenAI
     APIs, OpenInference REST/gRPC, Envoy ext_proc, WebSocket) and the gateway relays it
     without transforming it;
  3. **in-process**: a Go workload compiled into the gateway (TVM);
  4. **run to completion**: a job. The gateway starts the workload process and the job is
     complete when the process ends. No event is sent.
- The gateway owns the **common functions**: OpenTelemetry, health, limits and
  back-pressure, timeouts, logging, lifecycle. For a workload that already implements the
  protocol, the gateway is transparent and adds only these. For a plain function, the
  gateway and the Python worker implement the protocol on its behalf.

The architecture is that of a processor with triggers and runtimes, plus a pass-through
path and an open worker protocol, and with a much smaller scope: one upstream, same pod,
no platform features.

Nothing of Nuclio's naming, paths or configuration schema is kept. The contract with
DigitalHub Core is redefined in section 4 and Core is aligned to it. What is kept is what
users wrote: the Python handler entry points and the members of `context` and `event`.

Section 7 reviews the design: its strong points, its weak points and how each weak point
is mitigated.

## 2. Goals and non-goals

**Goals**

1. Remove `github.com/nuclio/nuclio`, `nuclio-sdk-go`, `nuclio/zap`, the Nuclio build
   images and the `nuclio-sdk` Python package. No Nuclio names in configuration, paths,
   environment variables or code.
2. Keep what each interface does today: event content, response handling, error codes,
   media pipelines and sinks.
3. Keep the Python handler API that user functions rely on: `init_context(context)`,
   `handler(context, event)`, and the members of `context` and `event` (section 4.3).
4. Let a workload that already implements an interface's protocol run behind the gateway
   unchanged, gaining only the common functions. This includes OpenAI-compatible servers.
5. Implement the common functions once, in Go, for every workload kind.
6. Be more efficient than today for Python functions, jobs and TVM, and add a bounded,
   measured overhead for pass-through (section 10).
7. Be operable standalone: health, OTLP telemetry, structured logs, signals.
8. Give Core a small contract: one configuration file with a published schema, a
   relocatable layer, a Python worker with no dependencies to install.

**Non-goals**

- Compatibility with Nuclio's `function.yaml`, `/opt/nuclio` layout, flags or wrapper
  protocol.
- A service mesh or API gateway. No routing between services, load balancing, retries,
  TLS termination, authentication, rate limiting per client. The gateway has exactly one
  workload, next to it in the same pod.
- An LLM gateway. No API-key validation, model routing or aliasing, token quotas, prompt
  caching or request rewriting on the `openai` interface.
- An OpenAI API implementation on behalf of a function. `openai` is pass-through only; a
  Python function that wants to expose such an API uses the `http` interface.
- Runtimes for other languages. Other languages are served through the worker protocol,
  or pass-through; the gateway ships a worker only for Python.
- Event sources Core never emits (cron, Kafka, Kinesis, PubSub, EventHub, v3io, MQTT,
  NATS, RabbitMQ), an admin API, `context.platform.call_function`, platform metric sinks.

## 3. Current state

### 3.1 What we use from Nuclio

Imports from Nuclio across `pkg/` (excluding tests):

| Package | Uses | Role |
|---|---|---|
| `nuclio/pkg/functionconfig` | 29 | trigger and function configuration types |
| `nuclio/logger`, `nuclio/zap` | 37 | logging |
| `nuclio/pkg/processor/runtime` | 28 | runtime configuration, `AbstractRuntime` (tvm) |
| `nuclio/pkg/processor/worker` | 23 | worker allocator |
| `nuclio/pkg/processor/trigger` | 21 | `AbstractTrigger`, `AllocateWorkerAndSubmitEvent`, `SubmitEventToWorker` |
| `nuclio-sdk-go` | 20 | `Event` interface, `Response`, error types |
| `nuclio/errors` | 20 | error wrapping |
| `nuclio/pkg/processor/controlcommunication` | 2 | job "complete" message |
| `nuclio/pkg/processor/trigger/cron` | 2 | `cron.Event` reused as job event |

`cmd/processor/app/processor.go` also registers every
Nuclio runtime and trigger, the webadmin server, the health server and the metric sinks.

### 3.2 Inefficiencies

Each item below was checked in the code.

1. **One Python process per worker, each running `init_context`**, and one pool per
   trigger. With two workers the model is loaded twice and `run.start_execution()` is
   called twice; two triggers double it again. In practice Core's services run **one**
   worker today: Core writes `maxWorkers: 2`, but the standalone processor of Nuclio
   1.14.2 reads only `numWorkers` (the conversion lives in Nuclio's platform layer, which
   is not in the processor), and starts one. Verified by starting the processor with each
   key. This repository's README and test configurations use `maxWorkers` too.
2. **Costly response encoding.** Events reach Python as msgpack. Responses come back as
   JSON with a base64 body (`nuclio_sdk/response.py`). Python log records travel over the
   same socket as JSON.
3. **A job is an event.** The job trigger builds an event, waits for a worker from a pool,
   submits the event over the socket, reads the response and reports completion through a
   control-message broker
   (`pkg/processor/trigger/job/trigger.go`). The processor then sleeps
   5 s before exiting. Measured on a laptop, a job whose handler does nothing takes 16 s
   from start to exit: 1 s, then 10 s waiting for the wrapper process to end until a
   timeout expires, then the 5 s sleep. Whether the 10 s wait also happens in the
   released Linux image is not verified. Core's job template does not use the event: it
   reads the run from `RUN_ID`.
4. **Large binary.** About 58 MB stripped (`.bin/processor-*`), pulled with the layer
   image on every pod start.
5. **Extra build stages and dependencies.** `handler-builder-python-onbuild` and `uhttpc`
   come from Nuclio. The wrapper needs its own Python requirements (`nuclio.txt`) in the
   environment.
6. **Workarounds for the worker model.** The extproc trigger keeps per-worker arrays
   (`events`, `activeContexts`, `timeouts`, `answering`) to map timeouts to requests.
7. **Port clash.** Webadmin listens on `:8081`, the MJPEG sink's default port.
8. **Telemetry in Python.** The processor produces no HTTP spans or metrics. The layer
   ships a Python helper for it,
   `pkg/processor/runtime/python/py/observable_executor.py`,
   which a handler has to call itself; what it measures costs handler time and misses the
   time spent waiting for a worker.
9. **TVM tensors take a JSON round trip.** For gRPC, the OpenInference trigger converts
   the request to the REST JSON form
   (`pkg/processor/trigger/openinference/grpc.go`, `ModelInfer`), the TVM
   runtime parses that JSON back into numbers
   (`pkg/processor/runtime/tvm/runtime.go`, `ProcessEvent`), and the
   same happens in reverse for the response, all inside one process.
10. **Everything must be an event.** A workload that already serves HTTP, an OpenAI API or
    OpenInference cannot sit behind the processor; it runs without the common functions.

## 4. Contract with DigitalHub Core

This section defines the new contract. Section 8 lists what changes for Core compared
with today.

### 4.1 Layer, binary and command line

The layer image stays `FROM scratch` and is mounted as an image volume. It is
**relocatable**: the gateway finds the other files relative to its own executable, so the
mount path is Core's choice. `/opt/dh` is used in this document.

| Path under the layer root | Content |
|---|---|
| `bin/dhgateway` | the gateway (static binary) |
| `bin/uv`, `bin/uvx` | as today |
| `python/dhserverless/` | the Python worker, as source, standard library only |
| `whl/` | wheels for the DigitalHub SDK and runtimes, as today |
| `requirements/common.txt` | DigitalHub SDK and runtime requirements, as today |

There is no requirements file for the worker: it has nothing to install. The gateway adds
`<root>/python` to `PYTHONPATH` of the Python processes it starts.

| Command | Use |
|---|---|
| `dhgateway run [--config <file>]` | run. Config path from the flag, else `DH_CONFIG`, else `/etc/dh/dh-gateway.yaml` |
| `dhgateway healthcheck` | probe the local health endpoint, exit 0 or 1 (Docker `HEALTHCHECK`) |
| `dhgateway validate --config <file>` | validate a config file against the schema and the support matrix, exit 0 or 125 |
| `dhgateway version` | version, build tags (for example `tvm`) |

The gateway is the container command. Core's launcher script no longer wraps it: the
script keeps its content (virtual environment, requirements installation) but is run by
the gateway as the workload's **prepare** step, before the workload starts (decision D12,
section 6.6.6). The health endpoint is therefore up while packages install.

### 4.2 Configuration file

One YAML file, with a JSON schema published with each release. Full reference in
section 6.9. What Core writes for the common cases:

```yaml
# Python service
version: 1
workload: {kind: python, handler: handler:handler, workers: 1}
interfaces:
  - {kind: http, port: 8080}
```

```yaml
# Python job: no interface attributes, no event
version: 1
workload: {kind: python, handler: handler:handler}
interfaces:
  - {kind: job}
```

```yaml
# OpenAI-compatible model server, started by the gateway
version: 1
workload:
  kind: server
  command: ["vllm", "serve", "/models/my-model", "--port", "8000"]
  http: http://127.0.0.1:8000
interfaces:
  - {kind: openai, port: 8080}
```

Interface attributes (`openinference`, `extproc`, `websocket`, `rtsp`, `mjpeg`, sinks)
keep the names documented in [README.md](../../README.md). They are this repository's
own. They move one level up: there is no `attributes:` wrapper.

### 4.3 Python handler API

Kept, because it is what user functions and Core's templates are written against:

- `PYTHONPATH` includes the home directory; `handler.py` and `main.py` live there.
- `init_context(context)` is optional and runs once per Python process.
- `handler(context, event)` can be `def` or `async def`.
- Environment: `PROJECT_NAME`, `RUN_ID`, Core credentials, user envs and secrets.

| Object | Members |
|---|---|
| `context` | `logger.{debug,info,warn,error}` and their `*_with(msg, **kw)` forms, `Response`, `user_data`, `worker_id` (a string, `"0"` for the first worker), attributes set by `init_context` |
| `event` | `id`, `trigger.{kind,name}`, `method`, `path`, `url`, `headers` (canonical names), `fields` (a dictionary), `content_type`, `body`, `size`, `timestamp`, `get_header()` |
| `event.body` | `bytes`; `None` for a request without a body. Decoded with `json.loads` when `content_type` is exactly `application/json` and the body parses: any JSON value, a string included. A charset parameter, an invalid body or an empty body leave it as `bytes`. |
| return value | `str` → 200 `text/plain`; `dict` → 200 `application/json`; `(status, body)` with a `str` body as text and any other body as JSON; `Response(body, headers, content_type, status_code)`, default content type `text/plain`, a `dict` body encoded as JSON; `bytes` → 200 `text/plain`; any other value → its `str()`; exception → 500 `text/plain` with the message and the traceback |
| no free worker | 503 with an empty body |

These rules are not taken from documentation: they are **recorded from today's processor**
by [test/behaviour](../../test/behaviour/README.md) and the gateway is tested against the
recording. New in the gateway: a `warning` alias on the logger; a generator return value is
streamed. Two results are deliberately not reproduced: a returned `list` is sent as JSON
(today the first element is sent as text, an accident of the wrapper's batching), and a job
fails only on a status outside 2xx (today on any status other than 200).

The types are owned by `dhserverless`. The gateway neither needs nor installs
`nuclio_sdk`, and no alias for it is shipped (decision D2). Code that imports it at run
time fails at import, where the package is absent, until it is changed. One caveat: the
DigitalHub Python runtime package (`digitalhub-runtime-python` 0.16.2b1) still declares
`nuclio-sdk` as a dependency, so the package is present wherever the SDK is installed,
the full image included. That goes away when the SDK drops the dependency; nothing here
should rely on it.

- Core's templates: `guardrail-handler.py` imports it at module level; the others only
  under `TYPE_CHECKING`. All are switched to `dhserverless`.
- The test and integration handlers of this repository are switched with their interface.
- User functions that import `nuclio_sdk` change the import to `dhserverless`, or add
  `nuclio-sdk` to their own requirements. The second works because a returned object is
  accepted by shape (`status_code`, `body`), not by class.

### 4.4 Ports, health and exit codes

| Port | Use |
|---|---|
| 8080 | default for `http`, `openai`, OpenInference REST |
| 9000 | default for OpenInference gRPC |
| as configured | `extproc`, `websocket`, media sinks |
| 8082 | health: `GET /startup`, `GET /ready`, `GET /live` (section 6.6.7). The only endpoint the gateway answers itself. |

Services: SIGTERM or SIGINT stops accepting work, finishes in-flight work and exits
within the grace period (default 30 s).

Jobs: the exit code of the gateway is the result of the run.

| Exit code | Meaning |
|---|---|
| 0 | the workload ended successfully |
| 1 | Python: the handler raised, or returned a status outside 2xx |
| 2 | Python: import or `init_context` failed |
| other | `command` workloads: the command's own exit code, unchanged |
| 124 | `timeout` of the job interface exceeded |
| 125 | invalid gateway configuration |
| 126 | the prepare step failed, or the workload could not be started |
| 128 + n | the workload was killed by signal n |

## 5. Options considered

| Option | Description | Decision |
|---|---|---|
| A. Pure Python | asyncio server, `grpc.aio`, PyAV for media | Rejected. Rewrites about 10k lines of tested Go; the GIL limits I/O and media decoding to one process; no place for TVM or non-Python workloads. |
| **B. Go gateway + out-of-process workload** | Go owns network, interfaces, sinks, common functions; workloads run behind it | **Chosen**, generalized as described in section 6: Python is one workload kind among several bindings. |
| C. Go host embedding CPython (cgo) | One process, CPython linked into the binary | Rejected. The layer is mounted into arbitrary base images with arbitrary Python versions; sub-interpreters and free-threaded Python are not usable with numpy/torch in practice. |

## 6. Design

### 6.1 Concepts

| Concept | Meaning |
|---|---|
| **Interface** | A protocol the gateway exposes or consumes on behalf of the workload. Was "trigger". |
| **Workload** | The executable that holds the user logic. One per gateway, shared by all interfaces. |
| **Binding** | How the gateway reaches the workload: worker protocol, pass-through, in-process, run to completion. |
| **Event path** | The interface turns its input into discrete, buffered events and calls the workload once per event. |
| **Stream path** | The interface relays the protocol to the workload without building events (HTTP reverse proxy, gRPC frame relay, WebSocket relay). Pass-through only. |
| **Pipeline** | The common functions applied to every call on either path: admission, deadline, telemetry, access log, error attribution. |

```
                 ┌──────────────────────── gateway (Go) ────────────────────────┐
 HTTP/gRPC/WS ──►│ interfaces ─► pipeline ─► binding ─────────────────┐          │
 RTSP/MJPEG ────►│   │           (limits, OTel, deadlines, logs)      │          │
                 │   └─► sinks                                        │          │
 job ───────────►│  supervisor (start, wait, exit code) ──────────────┤          │
                 │  health :8082 · config                             │          │
                 └────────────────────────────────────────────────────┼──────────┘
     ┌───────────────────┬───────────────────┬────────────────┬───────┴────────┬──────────────┐
     ▼                   ▼                   ▼                ▼                ▼              ▼
 worker protocol    worker protocol     HTTP event       pass-through     run to          in-process
 managed pool       external process    binding          (HTTP, OpenAI,   completion      (tvm, cgo)
 (Python function)  (unix/tcp socket)   (any HTTP        v2, ext_proc,    (Python job,
                                         server)          WebSocket)       any command)
```

### 6.2 Support matrix

Workload kinds: `python` and `worker` (worker protocol), `server` (a process that listens
on HTTP and/or gRPC; reached by pass-through only), `command` (a
process run to completion), `tvm` (in-process).

| Interface | `python` / `worker` | `server` (pass-through) | `command` | `tvm` |
|---|---|---|---|---|
| `job` | `python`: run the handler once, exit | – | run to completion | – |
| `http` | buffered event | reverse proxy, streaming | – | – |
| `openai` | – | reverse proxy + GenAI telemetry | – | – |
| `openinference` | v2 JSON event (as today) | REST proxy; gRPC frame relay; gRPC→REST translation | – | typed tensors |
| `extproc` | phase events (as today) | gRPC stream relay | – | – |
| `websocket` | message events (as today) | frame relay | – | – |
| `rtsp`, `mjpeg` | frame / chunk events | error | – | – |

- `rtsp` and `mjpeg` are source adapters, not proxies: the gateway is the client of the
  media source and turns the stream into events. There is no protocol to pass through,
  so they need a `python` or `worker` workload.
- A `server` workload never receives events (decision D5). An interface that could only
  reach it by building events is a configuration error, reported at startup.
- `job` is a lifecycle, not a protocol: no listener, no event, no pool. It cannot be
  combined with other interfaces.
- Only combinations with a named use case are implemented, in the order of section 9.
  Unsupported combinations fail at startup (exit 125) with a clear error.

### 6.3 Package layout

```
cmd/dhgateway/                   main, subcommands (run, healthcheck, validate, version)
pkg/config/                    config file reader, schema, validation
pkg/core/                      Event, Response, Workload + capability interfaces, errors
pkg/pipeline/                  admission, deadlines, telemetry, access log, body observers
pkg/workload/worker/           worker protocol: codec, managed pool, external dialer
pkg/workload/server/           HTTP and gRPC upstreams for pass-through
pkg/workload/command/          run to completion
pkg/workload/tvm/              existing runtime (build tag, cgo)
pkg/supervisor/                managed child processes, signals, readiness probes
pkg/iface/{job,http,openai,openinference,extproc,websocket,rtsp,mjpeg}/
pkg/iface/media/               latest-item buffer and rolling window of rtsp, mjpeg, websocket
pkg/sink/{rtsp,mjpeg,websocket,webhook}/          where the answers of a media interface go
pkg/obs/                       health server, OTel setup, logging
pkg/proto/inference/v2/        unchanged
py/dhserverless/               Python worker (reference worker-protocol implementation)
```

### 6.4 Core types and capability interfaces

Every workload implements `Workload`. A workload can also implement optional capabilities.
An interface asks for the capability it needs and, where it has an event path, falls back
to `Invoke`. This is the pattern `TensorMetadataProvider` already uses today.

```go
package core

type Event struct {
    ID          string
    Interface   string              // kind: "http", "rtsp", ...
    Name        string              // interface name from the config
    Method      string
    Path        string
    URL         string
    Headers     map[string]string
    Fields      map[string]any      // query params, frame_num, timestamps, ...
    ContentType string
    Body        []byte
    Timestamp   time.Time
}

type Response struct {
    StatusCode  int
    ContentType string
    Headers     map[string]string
    Body        []byte
    Stream      <-chan []byte // non-nil for streamed responses
}

// Workload: mandatory.
type Workload interface {
    // Invoke is the event path. Workloads without one return ErrUnsupported.
    Invoke(ctx context.Context, ev *Event) (*Response, error)
    Ready(ctx context.Context) error
    Close(ctx context.Context) error
}

// Optional capabilities.

// HTTPUpstream: the workload serves HTTP. Used by http, openai, openinference REST,
// websocket.
type HTTPUpstream interface {
    Transport() http.RoundTripper
    BaseURL() *url.URL
}

// GRPCUpstream: the workload serves gRPC. Used by openinference gRPC and extproc.
type GRPCUpstream interface {
    Conn() *grpc.ClientConn
}

// TensorInvoker: typed inference without JSON. Used by openinference with tvm.
type TensorInvoker interface {
    Infer(ctx context.Context, req *InferRequest) (*InferResponse, error)
}

// TensorMetadataProvider: kept from today's openinference trigger.
type TensorMetadataProvider interface {
    ModelTensors() (inputs, outputs []TensorDef)
}

// Runner: run to completion. Used by job. Implemented by python and command workloads.
type Runner interface {
    Run(ctx context.Context) (exitCode int, err error)
}

var (
    ErrBusy     = errors.New("gateway: no capacity")                 // 503 / RESOURCE_EXHAUSTED
    ErrTimeout  = errors.New("gateway: deadline exceeded")           // 504 / DEADLINE_EXCEEDED
    ErrUpstream = errors.New("gateway: workload unreachable or died") // 502 / UNAVAILABLE
    ErrShutdown = errors.New("gateway: shutting down")               // 503 / UNAVAILABLE
    ErrTooLarge = errors.New("gateway: event too large")              // 413 / RESOURCE_EXHAUSTED
)
```

Interfaces are registered by kind with a factory that receives its configuration, the
workload and the pipeline. The per-trigger `event.go` implementations of the SDK's event interface
are replaced by building a `core.Event` directly.

As implemented, the kinds are not registered by their packages: they are listed in one
table, `interfaceKinds` in `cmd/dhgateway/interfaces.go`, with for each kind what it
needs of a workload, the check of its attributes and the function that starts it (phase
8 of the plan; through phase 7 two switches in `main.go` named every kind). The packages
of the interfaces and of the workloads do not name each other's kinds, and meet through
the types above.

### 6.5 Pipeline: the common functions

The pipeline is the only place that implements the common functions. Both paths go through
it, so a pass-through call and a Python call are limited, timed, traced and logged by the
same code.

```go
type Call struct {
    Interface, Name string            // "openinference", interface name
    Operation       string            // route or RPC name, low cardinality
    Attributes      []attribute.KeyValue
    Carrier         propagation.TextMapCarrier // incoming and outgoing trace context
    RequestObserver, ResponseObserver BodyObserver // stream path only
}

type Pipeline interface {
    // Event path.
    Invoke(ctx context.Context, call Call, ev *core.Event) (*core.Response, error)
    // TryInvoke never waits for capacity (media interfaces).
    TryInvoke(ctx context.Context, call Call, ev *core.Event) (*core.Response, error)
    // Stream path: fn relays the protocol; the pipeline wraps it.
    Stream(ctx context.Context, call Call, fn func(ctx context.Context) (status int, err error)) error
}

// BodyObserver sees bytes of a relayed body as they pass. It must not block, must not
// keep p, and cannot change or delay what is relayed. Its failure never fails the call.
type BodyObserver interface {
    Write(p []byte)
    Attributes() []attribute.KeyValue // read when the call ends
}
```

For each call the pipeline does, in order:

1. **Admission.** A semaphore of `maxInFlight` slots. For the Python pool the default is
   `workers × concurrency`. For `server` workloads the default is **unlimited**, because
   such servers queue and batch on their own (a limit in front of an LLM server would
   defeat its batching). Waiting is bounded by `queueTimeout` (default 10 s); then
   `ErrBusy`. The bound is one for the whole wait: the time left after admission is given
   to the workload as a queue deadline, and the worker pool honours it while it waits for
   a free worker. That wait happens when a caller gave up on a plain handler that goes on
   running, or when a worker is restarting. If no worker is ready at all when the deadline
   passes, the error is `ErrUpstream`.
2. **Deadline.** Optional per-call timeout; client cancellation is propagated to the
   workload (`cancel` frame, closed upstream request, cancelled gRPC stream).
3. **Telemetry.** One server span and the metrics of section 6.10; trace context injected
   into the call to the workload.
4. **Access log.** One structured line per call with total and workload duration.
5. **Error attribution.** Errors produced by the gateway use the statuses of section 6.4
   and carry `X-DH-Gateway-Error: busy|timeout|upstream|shutdown|too_large` (gRPC: the same value in
   a trailer). A status produced by the workload is relayed untouched. This keeps "the
   gateway failed" distinguishable from "the workload answered with an error".
6. **Content capture** (opt-in, `OTEL_TRACING_CONTENT`): request and response bodies as
   span attributes, capped at a configurable size (default 8 KiB), on either path.

Media interfaces put a one-slot "latest frame" buffer in front of `TryInvoke`: a frame
that arrives while the workload is busy replaces the pending one (`dh.events.dropped`).
`processing_factor` keeps working as today. Section 6.7.4 has the details.

Content capture as implemented (`pkg/pipeline/content.go`):

- **The switch** is the environment, as the rest of the telemetry: `OTEL_TRACING_CONTENT`
  set to `true`, and `OTEL_TRACING_CONTENT_MAX_BYTES` for the limit (8Ki by default, at
  most 1Mi). It is off without an exporter of traces, with a line in the log that says
  so. A value that cannot be read leaves it off: telemetry does not keep a function
  from running. When it is on, the gateway logs a warning at start.
- **Attributes**: `dh.request.body` and `dh.response.body`, with `.size`, `.truncated`
  when the body was cut, and `dh.request.content_type`, `dh.response.content_type`. A
  body is never cut inside a character.
- **What is not text is counted, not kept**, and the span says why in
  `dh.request.body.omitted`: `compressed` for a body with a content encoding, `binary`
  for a content type that is not a textual one (a file upload, a frame of a camera, the
  messages of a gRPC call). A body without a content type is kept when it reads as
  text.
- **Event path**: the body of the event and the answer of the workload, or the first
  chunks of a streamed answer, when the span is recorded. **Stream path**: an observer
  that keeps the first bytes as they pass, next to those of the interface. It holds at
  most the limit, whatever the size of the body, and it is made for every call: whether
  a span is recorded is not known when the body begins, so a call that is not sampled
  costs the copy of at most the limit too.
- **gRPC.** The messages of a relayed call are counted and not kept, whatever format
  the client names for them. With `translate` the call is a REST request to the
  workload: its JSON and the JSON of the answer are kept, tensor data included up to
  the limit, and tensors sent as bytes after the JSON are counted. Such a body is on the
  span with its JSON, the size of the whole, `truncated`, and the content type it was
  sent with, `application/octet-stream`.
- **Size of the spans.** At the largest limit, 1 MiB, a batch of spans can pass what a
  collector accepts in one request (4 MiB by default over gRPC), and the whole batch is
  then lost. The limit is to be raised with the collector in mind.
- **Headers are not captured**, on either path, so credentials are in no span whatever
  this is set to.


`TryInvoke` asks for capacity before anything is recorded of the call. A media interface
asks at the rate of its source, and "not now" is the state of the workload, not a failure
of the gateway: it leaves no span, is not counted in `dh.gateway.rejected` and is not in
the access log. When the gateway has room and the workload itself has none, the call has
a span, which ends without an error status and with `dh.gateway.declined`. What a busy
workload costs is counted where it is known, in `dh.events.dropped`.

This replaces `AllocateWorkerAndSubmitEvent`, `SubmitEventToWorker`, worker indexes and
extproc's per-worker arrays. Jobs do not use the pipeline (section 6.6.5).

### 6.6 Workloads

#### 6.6.1 Worker protocol (`python`, `worker`)

The worker protocol is how the gateway drives a process that does not serve a network
protocol of its own. It is documented and versioned so any executable can implement it;
`dhserverless` (Python) is the reference implementation and the only one shipped.

**Connection**

| Mode | How |
|---|---|
| managed | The gateway starts `command` with a `socketpair` end inherited as fd 3. `workers` processes. No socket files, no ports. |
| external | The gateway dials `address` (`unix://…` or `tcp://…`). One connection; requests are multiplexed by id. |

A Python function is the managed mode with a generated command:

```
python3 -u -m dhserverless.worker --handler handler:handler --fd 3 --worker-id <i>
```

`python3` is taken from `DH_PYTHON`, else from `PATH`, in the environment left by the
prepare step (so the virtual environment it created is used). stdout and stderr are inherited, so worker logs go straight
to the container log.

The normative text is [docs/spec/worker-protocol.md](../spec/worker-protocol.md), with
test vectors; what follows is a summary.

**Framing.** Designed so the Python side needs only the standard library and bodies are
never encoded:

```
uint32 header length | uint32 body length | header (JSON object, UTF-8) | body (raw bytes)
```

The header is small metadata; the body is the payload as is. Unknown header keys are
ignored. Default maximum frame size: 64 MiB, of which 1 MiB is the room of the header. The
gateway announces the limit in `hello` and neither side sends a frame over it: an event
whose body does not fit is refused with `ErrTooLarge` (`maxBodySize` of an `http`
interface is capped at 63 MiB for this reason, and 0, which would mean no limit, is
refused: a request body is read into memory to become an event), and an answer that does
not fit becomes an `error` for that event only.

Gateway → worker:

| `t` | Header fields | Body | Meaning |
|---|---|---|---|
| `hello` | `v` (protocol version), `worker_id`, `max_frame` | – | first frame |
| `event` | `id`, `kind`, `name`, `method`, `path`, `url`, `headers`, `fields`, `content_type`, `ts`, `traceparent` | event body | event |
| `cancel` | `id` | – | best effort |
| `drain` | | – | stop taking new events |
| `stop` | `deadline` | – | terminate |

Worker → gateway:

| `t` | Header fields | Body | Meaning |
|---|---|---|---|
| `status` | `stage` (`importing`, `init_context`) | – | progress before `ready`, for the readiness detail |
| `ready` | `v`, `pid`, `concurrency` | – | sent only after `init_context` has returned; versions are checked here |
| `response` | `id`, `status`, `content_type`, `headers` | response body | complete response |
| `chunk` | `id`, plus `status`, `content_type`, `headers` on the first chunk | chunk | streamed chunk |
| `end` | `id` | – | end of stream |
| `error` | `id`, `message`, `traceback` | – | handler error → 500 |
| `fatal` | `message`, `traceback` | – | initialisation failed |

Frames of different `id`s can interleave, so one process can have several requests in
flight.

Why not HTTP to the worker, which would remove one binding: a standard-library Python HTTP
server is slow and does not multiplex, and a fast one is a dependency to install into
every user image. The frame codec is about a hundred lines on each side.

**Process model for Python**

- `workers`: number of processes. One pool for the whole gateway, shared by all
  interfaces (today: one pool per trigger).
- `concurrency` (default 1): requests in flight per process. A plain function with
  `concurrency` 1, the usual case, is served by a blocking loop with no event loop and no
  thread hand-over, which is what makes small requests cheaper than today. With a higher
  `concurrency` plain functions run on a thread pool of that size; `async def` handlers
  always run on the process' asyncio loop.
- `preload` (default `false`): run `init_context` once, `gc.freeze()`, then `fork` the
  workers so the model is shared copy-on-write. Opt-in: CUDA contexts and threads started
  during init do not survive a fork. How it is done is in the notes of phase 7
  (section 9).
- `context.worker_id` is set, as a string as today. Core's serve template calls
  `start_execution()` on worker 0 only (decision D4), so a run is started once whatever
  the number of workers.

**Python package `dhserverless`**

```
py/dhserverless/
  worker.py        service loop: frames in, dispatch to asyncio/threads, frames out
  job.py           job entry point: run the handler once and exit (section 6.6.5)
  protocol.py      framing codec
  types.py         Context, Event, Response, Logger (section 4.3)
  convert.py       return value -> response
  otel.py          parent context from traceparent, if opentelemetry is installed
```

- No third-party dependencies. It runs on any Python the user image provides (3.9 or
  later) straight from the layer, with nothing to install at container start.
- The JSON body auto-decode and return-value rules of section 4.3 are implemented here.

Shared memory for large payloads is not part of this design. With raw bodies, a
Unix-socket copy of a 1 MB frame is small next to the handler. It can be added behind the
same protocol if benchmarks show the need.

As implemented in phase 6 (`pkg/workload/worker`, `kind: worker`):

- **One pool for both modes.** What is at the other end of a link is either a process
  the gateway started or a connection to a worker it did not: the calls, their
  cancellation and the frame limits are the same code. A managed worker is `command`,
  started `workers` times, each with its connection as file descriptor 3 and its
  `worker_id` in `hello`.
- **How many calls a worker takes** is what it says in `ready`. `maxInFlight` defaults
  to the sum over the workers, as it does for Python.
- **An external worker** is reached on one connection. The gateway connects, and tries
  again every second while nothing listens: it may have started first. The first wait
  is bounded by `initTimeout`, after which the gateway exits with 126 and the log has
  what it was waiting for. A worker that says `fatal`, speaks another version of the
  protocol, or closes the connection before `ready` does not end the wait: its own
  container starts it again, and the gateway connects again. Why the last attempt was
  of no use is the detail of `workload.initialized` meanwhile.
- **Gates.** `workload.started` is the connection: `pending` with "connecting to …"
  and the error, `passed` with "connected to …", `failed` when a gateway that was ready
  loses it. `workload.initialized` is `ready`, with the stages of `status` frames as its
  detail before it.
- **When the connection is lost** the calls in flight fail with `upstream`, the gateway
  is not ready, and it connects again, at once and then every second, for as long as it
  takes. It stays live, as section 6.6.6 has it for an external workload.
- **At a stop** the gateway sends `drain` and closes the connection. It does not send
  `stop`: the worker is not its to end, and a gateway that restarts finds the function
  still loaded (0.4 s to ready in the end-to-end test, with an `init_context` of 0.5 s
  that does not run again).
- **Addresses** are held to the rule of a server's: a Unix socket or a loopback address
  unless `allowRemote`. The protocol has no authentication and no encryption.
  `workers` above 1 is refused with `address`.
- **The reference worker listens** with `--listen unix:///path` or `tcp://host:port` in
  place of `--fd`. It loads the function at the first `hello`, so that the gateway sees
  the stages, and once: later connections get `ready` at once. An async function keeps
  one event loop through all its connections, the one `init_context` ran on. What is in
  flight when a connection ends is given up and never answered on the next one. On
  SIGTERM it finishes the event it is handling and exits with 0; when idle, at once.
- **The specification** has a section for external workers (section 8 of
  [worker-protocol.md](../spec/worker-protocol.md)), and says what it left open before:
  a worker sends nothing before `hello`, and does not answer a `hello` of another
  version with `ready`.
- **Conformance.** `test/worker` drives a worker as the gateway does, with a codec of
  its own, and checks it section by section of the specification: 17 checks at first, against
  the reference worker and against a second one in Go written from the document alone
  (`test/worker/sampleworker`), each managed and listening, each with one event at a time
  and with four. `DH_WORKER_COMMAND` and `DH_WORKER_ADDRESS` point it at another worker.
  Writing it found a defect of the reference worker's new mode: a connection that it
  meant to close after a malformed frame stayed open, held by a buffered reader.

After the review of the phase (2026-12-28; the review documents are in the history of the repository), which found the
connection to a worker wanting when one side is slow, silent or leaves early:

- **A call is not held by the write of its event.** The call returns at its deadline,
  or when its client leaves, and the calls that wait to write after it stop waiting at
  their own deadlines. The frame is not cut: its rest is written behind the call, and
  `cancel` after it, so the worker and the other calls on it are untouched. The link is
  given up, which for an external worker means a new connection and for a managed one
  a new process, only when a write makes no progress for 20 s (`StallTimeout`), or at
  a stop, where what the gateway says to a worker is given two seconds. This is code
  that managed workers share and that phase 1 wrote. (The first form of this fix gave
  the link up as soon as a call ended with a part of its frame written. A busy worker
  was then killed by any client that sent a large body and left; the follow-up of the
  review found it.)
- **Streams, on a shared connection.** The reader of the connection used to wait for
  the reader of one stream, and every other answer behind it. A worker that takes one
  event at a time keeps that pacing, which is flow control from the client to the
  handler at no cost in memory. One that takes several has a queue for each stream,
  bounded at 8 MiB (`StreamBacklog`, not in the configuration): a stream that passes
  it is ended with an error, its client is cut, and the worker is sent `cancel`. The
  protocol has no flow control for one event, so the choice is between this bound
  and blocking; the specification states it.
- **The calls in flight are not bounded at the first start** for an external worker:
  the pool holds each call to what the worker takes now, and the pipeline has no bound
  of its own unless `maxInFlight` is set. The wait for a place is then inside the
  workload, and counted in `dh.gateway.upstream.duration` and not in
  `dh.gateway.wait.duration`.
- **States are reported in order**, under one lock, and the one that ends the wait of
  the start is reported before the start returns.
- **Why a connection was of no use is kept** until the worker is ready: a `fatal`, a
  frame that is not one (which the gateway says it closed for), are in the detail
  after the "connection refused" that follows them.
- **TCP connections are probed** from both sides after 10 s of silence, every 5 s, 3
  times.
- **The reference worker that listens** gives what connected 5 s to say `hello`; is not
  ended by a gateway that leaves while `init_context` runs, which for an async function
  it was; stops on a signal also while it waits for a `hello`; answers an event that
  arrived with the signal before it stops; takes the frame limit of each gateway;
  removes only a socket at its path, and at its end only its own; takes a mode for the
  socket; and warns when it listens beyond the loopback.
- **Refused by `validate`:** a port that is not one, a socket path that names a
  directory, and `restart` with `address`.
- **`extproc`** is shown each message whole, without a copy when it came in one piece:
  the member that names the phase is found also after a larger one.
- **A WebSocket connection whose frames are read** keeps its half-close: a client that
  ended its side still gets what the server answers.
- The conformance suite has three more checks, 20 in all: a first frame that is not
  `hello`, a gateway that leaves before `ready`, a peer that says nothing.

Left as it is, and said in the specification: with a `concurrency` above 1, a plain
handler that a closed connection left running keeps its thread until it returns, while
the next `ready` announces the full concurrency.

After the follow-up of that review, which found three defects in the fixes themselves:

- The end of a call interrupts its write from another goroutine. An interruption that
  came late, when its write was over, could end the write of the call that followed,
  which then failed with a timeout it never asked for. Each write now has a turn, and
  an interruption of another turn does nothing.
- What passes the chunks of a stream on stops waiting for its reader whenever the
  reader leaves: also after the gateway cut the stream itself, and after the worker
  had ended it with chunks still to pass. It used to wait for good in both cases.
- A response says when its stream was cut by the workload (`StreamCut`), and the
  `http` interface then ends the write that waits for the client: a client that reads
  nothing loses its connection and its place at once, as the documents said.
- `extproc` is shown the first bytes of a message and asks for the whole only when the
  phase is not in them: a message arrives in as many pieces as the connection
  delivered it in, 66 for one of a megabyte, and putting it together costs its size.
- The reference worker says it is idle before it looks whether it is to stop, at every
  wait: a signal between the two was noted and ended nothing.
- Why the last connection was of no use is part of the detail at any moment, also
  while the next attempt is under way and at the end of `initTimeout`.

After the second follow-up, which found those fixed and one limit left:

- **`workload.stallTimeout`** (decision of 2026-12-28: configurable). A worker that
  takes nothing of a frame for 20 s is given up. An `async` function that blocks its
  event loop takes nothing either, for as long as its code runs: with a `concurrency`
  above 1 and a second call that waits to be written, one that blocks for longer was
  ended like a frozen worker. The time is now the configuration's, for `python` and
  `worker` workloads, and `0s` is never. The README says that an `async` handler must
  not block its loop, what happens when it does, and the two ways out: a thread, or
  this setting. The other option of the review, not to give a managed worker up while
  it has calls in flight within their deadlines, was not taken: a worker frozen under
  calls without a deadline would never be found.
- A client that cancels within 50 ms of its own deadline was ended by that deadline,
  and the gRPC relay says so (`DEADLINE_EXCEEDED`, not `CANCELLED`): the client counts
  its deadline from when it sent the call, the gateway from when the call arrived, so
  the client always gives up first. Only a client that did cancel is read this way; an
  answer of the workload that arrives in that time is relayed as it is.
- The bytes of `Event.Body` must not change after the event was handed to a workload,
  also once `Invoke` has returned: the rule is written on the type, since the rest of
  a frame may be written after its call.
- How much of a message an interface is shown is one constant of the relay
  (`relay.HeadBytes`), which `extproc` uses.

#### 6.6.2 Events to a `server` workload: not supported

Delivering events to a plain HTTP server (one POST per frame, phase or message) is not
part of this design (decision D5). A `server` workload is reached by pass-through only.
A configuration that would need it, such as `rtsp` or `mjpeg` with a `server` workload,
is rejected by `dhgateway validate` and at startup with exit 125 and a message that names
the interface and the workload kind. A workload that needs events implements the worker
protocol.

If such a binding is needed later, it will use CloudEvents over HTTP; nothing in the
core types or the pipeline has to change to add it.

#### 6.6.3 Pass-through (`server`)

For a workload that already implements the interface's protocol. The gateway relays and
does not transform. It reads only what it needs for telemetry.

| Interface | Relay | What the gateway reads |
|---|---|---|
| `http` | `httputil.ReverseProxy`, immediate flush, no body buffering, HTTP/1.1 and h2c, Upgrade supported | method, route template if configured, status, sizes |
| `openai` | the same reverse proxy | operation from the path; model, streaming flag, token usage through body observers (section 6.7.1) |
| `openinference` REST | the same reverse proxy | model name and version from the path |
| `openinference` gRPC | `grpc.UnknownServiceHandler` with a pass-through codec: frames are forwarded without decoding | RPC name; `model_name`, `model_version`, `id` by scanning the first protobuf fields, without touching tensor contents |
| `openinference` gRPC, REST-only workload | existing gRPC ⇄ REST conversion (`translate: true`) | full request (decoded anyway) |
| `extproc` | the same gRPC stream relay | stream lifetime, message count per phase |
| `websocket` | frame relay in both directions | message count and sizes |

Options, all off by default because they need decoding or buffering:

- `validate: true` on `openinference`: apply today's tensor validation before relaying.
- `maxBodySize` on `http` and `openai`: enforced with a counting reader, no buffering.

The gateway answers no relayed route itself: `/v2/health/*`, `/v1/models`, `/health`,
gRPC health and reflection all reach the workload. Probes use `:8082` (section 6.10).

As implemented in phase 5 (`pkg/iface/relay`, used by the three interfaces):

- **What a request gains on its way.** The peer the gateway saw is added to
  `X-Forwarded-For`, and what a proxy before the gateway wrote in the `Forwarded` and
  `X-Forwarded-*` headers is kept. `traceparent` is that of the gateway's span when
  telemetry is on, and the client's own otherwise. Nothing else: the `Host` the client
  named, the query as written, parameters that do not parse included, no
  `Accept-Encoding` of the gateway's own, no decompression.
- **Protocols.** Clients speak HTTP/1.1 or HTTP/2 without TLS to the gateway. The
  gateway speaks HTTP/1.1 to the workload, and HTTP/2 with prior knowledge for requests
  whose content type is `application/grpc`, so gRPC also passes through the `http`
  interface. There is no setting for it.
- **Both directions at once.** A workload may answer while it still reads the request.
  The relay reads and writes at the same time, also over HTTP/1.1, where a server of Go
  does not by default. Request trailers are relayed. A body that passes `maxBodySize`
  after the workload has begun to answer is still the client's error (`too_large`): the
  answer is cut, and the workload is not blamed for it.
- **Upgrades.** A connection is counted as upgraded when the gateway has taken the
  connection of the client over, not when the workload answered 101: an upgrade that
  cannot be carried out, such as a switch to another protocol than was asked for, is
  answered 502 with `upstream`. On a stop, upgraded connections are waited for like
  requests, until `drainTimeout`, and cut then (section 6.8).
- **Hop headers.** A header that the client names in `Connection` is not carried on,
  the `Forwarded` and `X-Forwarded-*` ones included.
- **A defect of the gateway is not the workload's failure.** A panic in the code of an
  interface while a request is relayed is logged with its stack and answered 500
  without `X-DH-Gateway-Error`; it is not reported as `upstream`.
- **A gRPC status without a message** is the head of the answer and its end at once. It
  is not flushed ahead of the end, as every other head is: a client would see a stream
  that ends without a status.
- **gRPC frame relay.** One server with no service registered and a codec that does
  not decode, so every method of every service is relayed, as the bytes it came in.
  Metadata passes in both directions, binary values included; the deadline of the
  client is the deadline of the call to the workload; the status of the workload comes
  back with its message and details. The workload sees the `:authority` the client
  named, as it sees the `Host` of an HTTP request, and the `grpc-` metadata that is not
  of one connection (`grpc-trace-bin`, `grpc-previous-rpc-attempts`). What belongs to a
  connection is written anew for the other: `content-type`, `te`, `grpc-timeout`, which
  is carried as the deadline, `grpc-encoding` and `grpc-accept-encoding`, since a
  message that the client compressed reaches the workload uncompressed over the
  loopback interface, and the `user-agent`, which is that of the gateway. The limits on
  the size of a message are the workload's: the relay has none, except for the message
  that `validate` decodes (below).
- **Reading the first message.** An interface that reads the first message of a call
  (`openinference`, for the name and the version of the model and the `id` of the
  request, which is the span attribute `dh.request.id`) is shown it before the call is
  opened on the workload. A call it refuses, with `validate`, is one the workload never
  hears of. Nothing flows until that message is there, in either direction, which fits
  the methods it is read of: their client sends first. The wait is part of the call:
  the `timeout` of the workload ends it (`timeout`), and so does a shutdown that stops
  waiting (`shutdown`). The `ModelInfer` message that `validate` decodes has the limit
  of a REST request, 512 MiB: a larger one is refused with `RESOURCE_EXHAUSTED`, and
  its span still has the model and the `id`, read from where the message begins.
- **Whose error it is.** An `UNAVAILABLE` without an answer from the workload, while
  the connection to it is not established, is the gateway's (`upstream`). A deadline
  that passed is the client's when the client set it, and then not an error of the
  gateway; it is the gateway's (`timeout`) when it is the `timeout` of the workload.
  Both are read from the clock, since either side may notice first. A call that the
  gateway cuts when it stops waiting at a shutdown is `shutdown`, not a client that
  cancelled.
- **`translate`** answers the whole service from the REST API of the workload:
  `ModelInfer`, and also liveness, readiness and metadata, which the gateway does not
  answer from its own configuration. The metadata of the call becomes headers of the
  request, except binary values. The conversion of tensors is that of the event path,
  with one difference. A `BYTES` tensor with an element that is not valid UTF-8, an
  image for one, cannot be written in JSON. A function is given it in base64 with the
  parameter `content_type: base64`, which is a convention of this gateway and of
  MLServer; Triton and KServe would take the base64 text for the data. A server is
  therefore sent such a tensor as bytes after the JSON, with the binary data extension
  of the protocol (`Inference-Header-Content-Length`, `binary_data_size`), and is asked
  for its outputs in the same form (`binary_data_output`). An answer with binary
  outputs is turned into raw contents as it is, or into typed contents for a client
  that sent typed contents. A server without the extension refuses the request in its
  own words, which the client is given. A model name or version that is empty, `.` or
  `..` is refused with `INVALID_ARGUMENT`: in a path it would name another route. An
  answer over 512 MiB is refused with `RESOURCE_EXHAUSTED`. An answer that cannot be
  read, a wrong `Inference-Header-Content-Length` included, is `INTERNAL`: the workload
  answered, so the call is not one to send again, as `UNAVAILABLE` would say it is.
- **`validate`** checks what it can read and leaves the rest to the workload,
  unchecked: a REST request that carries tensors as binary data after the JSON (the
  binary data extension), a compressed REST request, and a tensor whose data are in
  shared memory (`shared_memory_region`, an extension of Triton), over REST and gRPC.
  Any client can send a request of the first two kinds, so `validate` is a help against
  mistakes and not a guard. Over gRPC the message is decoded to be checked, which takes
  several times its size: one over 512 MiB, the limit of a REST request, is refused
  with `RESOURCE_EXHAUSTED`.

As implemented in phase 6, for `extproc` and `websocket`:

- **`extproc`** in front of a server is the gRPC frame relay of `openinference`, with
  one addition: an interface can be shown the first bytes of every message of a call,
  in both directions, and add attributes to the span when the call ends. Of each
  message the gateway reads which phase it is of, which is the number of the first
  member of `ProcessingRequest` or `ProcessingResponse` that names one, and nothing of
  the headers and bodies. A stream is one call: its span has the messages each way, the
  count of each phase Envoy asked about, and whether the processor answered the request
  itself (`immediate_response`). The counter `dh.extproc.messages` has direction and
  phase. Health and reflection are relayed like any call. `type` and
  `processingOptions` are refused: the server is the processor. `maxConcurrentStreams`
  and `gracefulShutdownTimeout` keep their meaning, the second as a shorter wait than
  `drainTimeout` and unset by default.
- **`websocket`** in front of a server is the HTTP relay, with its upgrades: the bytes
  of the connection are copied both ways, so the handshake, the subprotocol, the
  extensions (compression among them), pings and the closing handshake are between the
  client and the server. The frame relay of the plan is this, and not a WebSocket
  ended on each side: that would negotiate extensions twice and frame messages anew.
  What the interface adds is a reader of frame heads on the bytes as they pass. It
  counts complete messages and the bytes of their payloads, as they are on the wire,
  in each direction, and notes the status of a close frame. Bytes that are not frames
  of the protocol stop the reading, not the relay. The counters `dh.websocket.messages`
  and `dh.websocket.message.bytes` grow during a session, which may last hours; the
  span has the totals when it ends.
- **A connection is a call** for as long as it is open, as section 6.8 has it for
  upgrades: `workload.maxInFlight` is the bound on clients, and `max_clients`, like the
  attributes that shape events, is refused in front of a server. A request without an
  upgrade is relayed like any other: the gateway answers no path itself.
- **The same reader counts the messages of `/realtime`** on the `openai` interface.
  The plain `http` interface does not read upgraded connections.

#### 6.6.4 In-process (`tvm`)

The TVM runtime stays in-process (cgo, build tag, one OS thread owning each copy of the
Relax VM) and becomes a `Workload` that also implements `TensorInvoker` and
`TensorMetadataProvider`.

- gRPC with `raw_input_contents`: the raw bytes are handed to TVM as tensors backed by the
  request buffer; outputs are returned as `raw_output_contents`. No JSON, no per-element
  conversion.
- gRPC with typed `contents` and REST: decoded once, directly into typed tensors.
- `Invoke` remains for the JSON form.

This removes the round trip of section 3.2 item 9. The alternative deployment, the Rust
TVM runtime as a `server` workload behind OpenInference pass-through, needs no extra code
and gives crash isolation at the cost of one relay hop; section 10 measures both.

#### 6.6.5 Run to completion (`job`)

A job is not an event. The gateway starts the workload process, waits for it and exits
with its result. There is no socket, no frame, no pool, no completion message and no
delay at the end.

```
dhgateway run
  └─ run the prepare step, if any (failure: exit 126)
  └─ start the workload process (stdout/stderr inherited, TRACEPARENT in the environment)
  └─ forward SIGTERM/SIGINT; enforce the optional timeout
  └─ wait; record span, duration and exit code; flush telemetry
  └─ exit with the code of section 4.4
```

**Python.** The generated command is `python3 -u -m dhserverless.job --handler
handler:handler`. It does, in one process:

1. import the handler module (failure: exit 2);
2. build `context`; call `init_context(context)` if defined (failure: exit 2);
3. call `handler(context, event)` once. `event` is a job event: `trigger.kind == "job"`,
   empty body. An `async def` handler runs on the same event loop as an async
   `init_context`, as it does in a service;
4. exit 0, or 1 if the handler raised or returned a status outside 2xx.

SIGTERM is turned into an exception in the main thread, so `finally` blocks run; Core's
job template relies on one to call `end_execution()`. An async handler that is waiting
when the signal comes is cancelled and unwound on its event loop, so its `finally` blocks
run too and may `await`; tasks it left running end the same way when the job is over.

Core's job template reads the run from `RUN_ID`, so the event carries nothing. For other
uses, the optional `input` attribute of the job interface (inline value or file) is made
available to the workload as a file named by `DH_JOB_INPUT`; for Python it is also
`event.body`.

**Any command.** `workload.kind: command` runs `command` the same way and propagates its
exit code unchanged.

What the gateway adds to a job is one span and its metrics, signal handling, the timeout
and uniform exit codes. It is not in any data path. Where none of that is needed, running
`python3 -m dhserverless.job` without the gateway gives the same result.

#### 6.6.6 Managed and external workloads

A workload is **managed** when the gateway starts it (`python`, `command`, and `worker` or
`server` with `command` set) and **external** otherwise.

| | Managed | External |
|---|---|---|
| Started by | the gateway, as a child in the same container | someone else (sidecar container, same container entrypoint) |
| Signals | forwarded to the child's process group | not the gateway's concern |
| Zombies | the gateway is a child subreaper and reaps | – |
| stdout/stderr | inherited | – |
| Exit | service: according to `restart` (below), in-flight calls fail with `ErrUpstream`; job: the run is over | calls fail with `ErrUpstream` until the probe passes again |
| Liveness | fails after 5 consecutive failed restarts | never fails because of the workload |

**Prepare step.** `workload.prepare` is a command the gateway runs once, to completion,
before it starts a managed workload (services and jobs). Core uses it for its launcher
script: create the virtual environment, install the requirements.

- The gateway starts first, so the health endpoint answers during the step and reports
  it as the `workload.prepared` gate with its duration (section 6.6.7).
- Output is inherited. A non-zero exit, or `prepare.timeout` expiring, stops the gateway
  with exit 126.
- A separate process cannot change the environment of the workload by itself. The step
  can write `NAME=value` lines to the file named by `DH_PREPARE_ENV`; the gateway adds
  them to the workload's environment. The launcher uses it for `VIRTUAL_ENV`, `PATH` and
  `HOME`.
- The step is not run again when a worker or server is restarted in place.
- The gateway contains no Python packaging logic: what is installed and how stays in
  Core's script.

`restart` says what happens when a managed service process exits:

- `always`: restart it in place with backoff (1 s to 30 s). Default for the Python pool,
  where one worker of several died.
- `never`: drain and exit with the child's exit code, so Kubernetes restarts the container
  and reports the reason and the restart count. Default for a managed `server`: it is the
  whole workload, reloading it takes as long as a container restart, and today an engine
  that dies is visible on the pod.

#### 6.6.7 Readiness

Readiness is an explicit, ordered list of **gates**. The gateway is ready when every gate
has passed. Each gate has a name, a state and a detail text; all of them are returned by
the health endpoint, logged on every change and counted in the metrics (section 6.10).

| Gate | Passes when |
|---|---|
| `workload.prepared` | the prepare step exited with 0; `skipped` when there is none |
| `workload.started` | managed: the process is running; external: the connection is established |
| `workload.initialized` | the workload has finished loading what it needs to answer (per kind, below) |
| `workload.warm` | optional: one real request was answered |
| `interfaces.listening` | the interfaces have opened their ports |

The gates pass in this order. Interfaces open their ports only after the workload gates,
so before the first readiness a client gets "connection refused", never a request that
waits on a model that is still loading.

**Python: ready when `init_context` is complete.**

- A worker sends `ready` only after the handler module is imported, `init_context(context)`
  has returned (awaited when it is `async def`) and the handler is resolved. Before that
  it sends `status` frames (`importing`, `init_context`), so the detail text can say
  "init_context running in 1 of 2 workers for 42 s".
- At startup `workload.initialized` needs **every** worker. Afterwards the gateway stays
  ready while at least one worker is ready, and reports the reduced capacity in the
  detail text.
- With `preload`, `init_context` runs once in the parent; the gate passes when every
  forked worker has reported `ready`.
- `init_context` raising, or `initTimeout` expiring, is not "not ready forever": the
  gateway logs the traceback and exits with code 2, so the pod shows the failure.
- Whatever must be finished before traffic belongs in `init_context`. Work it starts in
  the background is not waited for.

**OpenAI servers: ready when the models are loaded.**

`workload.initialized` is made of up to two checks, both repeated every `period`:

1. `readiness.httpGet`: the engine's own health route answers 2xx.
2. `readiness.models`: `GET /v1/models` answers 200 and lists every given name. Core puts
   there the served model name and the names of the adapters. Without names the check
   cannot say anything about models and is left out.

`workload.warm`, when `readiness.warmup` is set, sends one real request once per workload
start and requires a 2xx answer:

```yaml
readiness:
  httpGet: /health
  models: [my-model]
  warmup:
    path: /v1/chat/completions
    body: {model: my-model, messages: [{role: user, content: ping}], max_tokens: 1}
    timeout: 5m
```

"Listed" and "loaded" are not the same thing for every engine: an engine that loads
lazily lists a model that is only on disk. The warm-up request is the one check that
means "the model is in memory and answers" whatever the engine, at the cost of one
inference at start. It is marked as internal and is not counted as user traffic.

**Other workloads**

| Workload | `workload.initialized` |
|---|---|
| `worker` (non-Python) | `ready` frame from every process |
| `server` + `http` | TCP connect, or `readiness.httpGet` |
| `server` + `openinference` | `GET /v2/health/ready` or gRPC `ServerReady`; with `readiness.models`, also `GET /v2/models/<name>/ready` |
| `server` + `extproc` | gRPC connection ready |
| `tvm` | model loaded into the VM |
| job | no gates; the health endpoint reports live and ready while the job runs |

`readiness.{period, timeout, failureThreshold}` tune the repeated checks. After startup,
`failureThreshold` consecutive failures make the gateway not ready again; `workload.warm`
is run again only after the workload restarts.

As implemented in phase 5 (`pkg/workload/server`):

- `readiness.tcp: true` asks for a connection only, in place of the check of the
  protocol, and `readiness.grpc: true` asks over gRPC what is asked over HTTP by
  default. A server that has gRPC only is asked over gRPC without it. With an `openai`
  interface, whose APIs are HTTP, `readiness.grpc` is refused at startup, as `httpGet`
  and `models` are when they do not fit the server. A path of `httpGet` is asked as it
  is written, with its query.
- The connection to a gRPC server is tried again at about the period of the checks,
  and at once when a check fails: with the defaults of gRPC the wait between two
  attempts grows to two minutes, and a server that listens late would be seen that
  late, by the checks and by the relay alike.
- The warm-up request carries the header `X-DH-Warmup: 1`. An answer that is not 2xx
  leaves the gate as it is (`pending` while the gateway starts, `failed` once it had
  been ready), and the request is sent again at the next period: an engine that answers
  503 while it loads is waited for.
- An external server that can no longer be connected to is taken to have restarted:
  `workload.started` fails, with `workload.initialized` and `workload.warm`, and the
  warm-up request is sent again when it is back. A
  connection that is refused says so at once. One that only takes too long, as with a
  server under load, does when `failureThreshold` of them failed in a row: a warm-up
  request may cost an inference.
- `initTimeout` bounds the first wait for the server, all of it: the checks, the
  warm-up request, which is cancelled when the time is over, and the waits between
  two starts with `restart: always`. When it passes the gateway exits with 126, and the
  log has what did not pass. It bounds nothing after the first readiness: a server that
  exits later is started again however long ago that was.
- A managed server that exits before it was ever ready ends the gateway with its own
  exit code (1 when that is 0), as one that exits later does. With `restart: always`
  the gates go back while it is started again, `workload.warm` included: to `pending`
  for a gateway that was never ready, to `failed` for one that was. The gateway is not
  live after five restarts in a row that did not bring it back.
- What a managed server started goes with it. When the server has exited, the
  processes left in its group are killed before it is started again or the gateway
  exits: a worker that outlives its parent holds the port and the memory that the next
  server needs. A stop that comes while the server is being started stops it too.

**How it is exposed**

| Endpoint | Answer |
|---|---|
| `GET /startup` | 200 once all gates have passed for the first time, then always 200. For a Kubernetes `startupProbe` with a long budget, so slow model loading does not need a loose liveness probe. |
| `GET /ready` | 200 while all gates pass; 503 otherwise and while draining |
| `GET /live` | 200 unless a managed workload exceeded its restart budget |

All three return the same JSON body, so the reason is visible to a person and to Core:

```json
{
  "ready": false,
  "phase": "initializing",
  "gates": [
    {"name": "workload.prepared", "state": "passed", "after": "37.5s"},
    {"name": "workload.started", "state": "passed", "after": "0.4s"},
    {"name": "workload.initialized", "state": "pending", "for": "42s",
     "detail": "init_context running in 1 of 2 workers"},
    {"name": "workload.warm", "state": "skipped"},
    {"name": "interfaces.listening", "state": "waiting"}
  ]
}
```

Each gate change is one log line with the time it took ("workload.initialized passed
after 83.2s").

### 6.7 Interfaces

Interfaces keep what they do today. What changes is the call into the pipeline and, where
it applies, the choice of path.

| Interface | Event path | Stream path (pass-through) |
|---|---|---|
| `job` | – | – Run to completion (section 6.6.5). |
| `http` | `net/http` with h2c. Any method and path; query to `fields`; body buffered up to `maxBodySize` (default 4 MiB). A generator return value is sent chunked. | Reverse proxy. |
| `openai` | – | Reverse proxy with GenAI telemetry (section 6.7.1). |
| `openinference` | Today's REST and gRPC servers, validation, conversion. Uses `TensorInvoker` when available, else the JSON event. | REST proxy, gRPC relay, optional translation. |
| `extproc` | Today's phases and processor types (`preprocessor`, `postprocessor`, `observeprocessor`, `wrapprocessor`). Each stream has a context; worker timeouts become deadlines. Graceful stop within `gracefulShutdownTimeout`. | gRPC stream relay. Processor types do not apply. |
| `websocket` | Today's stream and discrete processors, one for each client. Replies go to the connection that sent the message (today: the last connected client). Section 6.7.4. | Frame relay. |
| `rtsp`, `mjpeg` | Today's pipelines, reconnect logic and sinks, with the latest-frame buffer. Section 6.7.4. | – |

#### 6.7.1 `openai` interface

Purpose: put an OpenAI-compatible server (vLLM, llama.cpp server, a custom container)
behind the gateway and get uniform GenAI telemetry, health, limits and logs, without the
gateway implementing or constraining the API.

**Rule: relay everything, recognise what is known.** Every request on the interface's
port is relayed unchanged, whatever its path. A table of known operations only decides
what telemetry is produced. A new or vendor-specific endpoint therefore works on the day
it appears, as generic HTTP. Operations are matched by path suffix, so `/v1/...` and
prefixed forms such as `/openai/v1/...` are both recognised.

| Path suffix | Request / response | What the gateway reads |
|---|---|---|
| `/chat/completions` | JSON / JSON or SSE | model, `stream`, usage, finish reason, response id, time to first chunk |
| `/completions` | JSON / JSON or SSE | same |
| `/responses` | JSON / JSON or typed SSE events | model, `stream`, usage (from the body or the `response.completed` event) |
| `/embeddings` | JSON / JSON | model, usage |
| `/audio/transcriptions`, `/audio/translations` | multipart / JSON, text or SSE | `model` form field, sizes |
| `/audio/speech` | JSON / audio stream | model, time to first byte |
| `/images/generations`, `/images/edits` | JSON or multipart / JSON | model |
| `/moderations` | JSON / JSON | model |
| `/realtime` | WebSocket upgrade | session duration, message counts. Only the WebSocket transport passes through an HTTP relay. |
| `/rerank`, `/score`, `/pooling`, `/classify` (engine extensions) | JSON / JSON | model, usage when present |
| `/models`, `/files`, `/batches`, `/tokenize`, `/detokenize`, engine-native APIs (`/embed`, `/api/chat`, …), anything else | any | route only; relayed as generic HTTP |

**How the bodies are read.** Through `BodyObserver`s on the relay (section 6.5). Bytes are
forwarded as they arrive and the observer sees a copy of each chunk; nothing is held back
and the body is never rebuilt.

- JSON request: a scanner that tracks nesting depth and string state and compares
  top-level keys only (`model`, `stream`, `max_tokens`, `temperature`). It skips over
  values without decoding them, which matters for prompts with inline images.
- JSON response: the same scanner for `id`, `model`, `usage`, `choices[].finish_reason`.
- SSE response: the time of the first event that carries output (as implemented,
  below); then each event is checked with a byte search for `"usage"` and only matching
  events are parsed.
- A compressed response body is not decoded: its usage attributes are left unset and
  `dh.gateway.observe.skipped` is incremented.
- A scan error leaves the attribute unset. It never affects the relayed call.

**Telemetry.** OpenTelemetry GenAI semantic conventions, pinned to one version in phase 5
(they were still marked as in development when this was written):

- span attributes: `gen_ai.operation.name`, `gen_ai.request.model`,
  `gen_ai.response.model`, `gen_ai.response.id`, `gen_ai.response.finish_reasons`,
  `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`. The operation name uses the
  convention's value where one exists (`chat`, `text_completion`, `embeddings`) and the
  path suffix otherwise;
- metrics: request duration, time to first token, time per output token, token usage by
  type (section 6.10). Metric attributes use the model reported by the server, not the
  one sent by the client, to keep cardinality bounded;
- content capture is opt-in and capped, as on every interface.

As implemented in phase 5, with version 1.41.0 of the conventions, the last one that the
OpenTelemetry Go module carries for generative AI:

- The names are written out in `pkg/iface/openai/observe.go`, so that the version
  followed changes on purpose and not with a dependency. The histograms have the
  bucket boundaries the conventions advise.
- `gen_ai.provider.name`, which the conventions require, is what the `provider`
  attribute of the interface says, on the spans and the metrics. The gateway does not
  know which engine it is in front of, and `openai` would be a guess, so the attribute
  is left out when the configuration does not name it. Core knows the engine it starts
  and writes it.
- The span of a call is named by its operation when it starts, and by operation and
  model once the server has named the model in its answer.
- Span attributes also carry `gen_ai.request.stream`, `gen_ai.request.max_tokens`,
  `gen_ai.request.temperature` and `gen_ai.response.time_to_first_chunk`. Metrics carry
  `error.type` for a call that failed: the status of the server, the reason of a
  gateway error, `client_closed`, or `internal` for a defect of the gateway.
- The token usage is the metric the conventions define, `gen_ai.client.token.usage`,
  though it is measured at the server side of the call.
- `/realtime` is relayed as an upgraded connection. The duration of the session is
  recorded and, since phase 6, its messages and their bytes in each direction, read from
  the heads of the frames as they pass (`dh.websocket.messages.received` and `.sent` on
  the span, the counter `dh.websocket.messages`; section 6.6.3).
- The time to the first token of a stream is taken at its first event that carries
  output. An event that has a `type` is read by it alone, and carries output when the
  type ends with `delta`: `response.created` repeats the request, whose metadata and
  tools have keys of the client's choosing. A chunk without a type, of a chat or of a
  completion, carries output with a text that is not empty, a tool call or audio.
  Events that only say the answer has begun (`response.created`, a chunk with the role
  alone) do not count. A stream in which nothing is recognised as output is timed at
  its first event.
- A `null` in a request leaves its attribute unset.
- An event of a stream that is longer than 256 KiB, as the last event of a response
  that repeats the whole of it, is not held: its usage, model, id and the reasons its
  choices ended are read as its pieces pass.
- `dh.gateway.observe.skipped` has the attributes `body` (`request` or `response`) and
  `reason`: `compressed`, or `split_event` for a stream with an event in several data
  lines, which are read one by one.
- A call the gateway refuses before relaying it, for lack of capacity or because it is
  stopping, is in `gen_ai.server.request.duration` with its `error.type`, like one that
  failed later.
- The model in the metrics is the one the server names. This bounds the series only if
  the server names its own model, and not the one a client asked for: llama.cpp's
  server does, and its check asks for a made-up name to see it. An engine that repeats
  the name of the client would need a bound in the gateway, which there is not.
- Content capture (`OTEL_TRACING_CONTENT`, section 6.5) records the bodies as they
  are, cut at the limit: the request as the client wrote it, and the answer or the
  first events of a stream. The structured form of the conventions
  (`gen_ai.input.messages`, `gen_ai.output.messages`) is not produced: it needs the
  messages parsed and the deltas of a stream put together, and a body that was cut
  cannot give it.

**Streaming and cancellation.** Responses are flushed as they arrive. When the client
disconnects, the upstream request is cancelled at once, so the server stops generating.
No idle timeout is applied to a stream unless `timeout` is set.

**Token usage in streams.** A chat stream carries usage only when the client asked for it
(`stream_options.include_usage`). The gateway does not add the option, because that would
change the request and the response. Without it the stream's usage attributes and
metrics are simply absent. Whether to offer an opt-in rewrite is deferred (D6).

**Errors.** Errors produced by the gateway on this interface use the OpenAI error body
(`{"error": {"message", "type", "code"}}`) with the statuses of section 6.4 and
`X-DH-Gateway-Error`, so OpenAI client libraries report them correctly. Errors from the
workload are relayed untouched.

**Sensitive data.** `Authorization` and other credential headers are relayed and never
logged or put on spans. Access-log lines for this interface carry no bodies and no query
strings. The gateway does not check credentials (section 2).

**Attributes.** `port` (default 8080); `observe: usage | route` (default `usage`; `route`
turns body observation off and keeps only path-level telemetry); `provider` (the name of
the engine, unset by default); `maxBodySize` (unset by
default, since multimodal requests are large). Admission is unlimited by default.

#### 6.7.2 Fit with Core's OpenAI-like runtimes

Checked against Core's `runtime-model-serve` and `runtime-kubeai` sources, last on the
`main` branch at commit `e56c923` (2026-12-23). The engines Core starts itself all have
the same shape: one container, one command, one HTTP port
bound to `0.0.0.0`, advertised as `<service>/v1` with app protocol `openai`. That is the
shape the `openai` interface expects, so they fit topology T1 with the layer volume:

| Runtime | Core today | Behind the gateway | Readiness | Notes |
|---|---|---|---|---|
| vLLM (text, pooling, speech) | `python3 -m vllm.entrypoints.openai.api_server … --host 0.0.0.0 --port 8000` | same command as `workload.command`, bound to loopback | `httpGet: /health`, `models: [<served name>, <adapters>]` | `/tokenize`, `/pooling`, `/score`, `/rerank` relayed. The engine's own OTLP traces (`--otlp-traces-endpoint`) nest under the gateway span. |
| SGLang | `/opt/sglang/bin/sglang serve … --host 0.0.0.0 --port 30000` | same | `httpGet: /health` | – |
| TEI | `text-embeddings-router … --hostname 0.0.0.0 --port 3000` | same | `httpGet: /health` | `/v1/embeddings` recognised; native `/embed`, `/rerank`, `/predict` relayed with route-level telemetry. |
| Ollama | `entrypoint.sh <model> <alias>`: starts the server, pulls the model, creates the alias | the script as `workload.command`, `OLLAMA_HOST` on loopback | `models: [<alias>:latest]` and a warm-up request | The server listens before the model is pulled, and lists a model, with its tag, before it is in memory. The script names the server's port for its own calls, and has to follow a change of it. Native `/api/*` (NDJSON) relayed with route-level telemetry. |
| HuggingFace (KServe server) | Open Inference v2 on 8080, gRPC on 8081 | not adopted | – | Deprecated in Core: nothing is done for it. It would fit the `openinference` pass-through, with its OpenAI-style paths relayed at route level only, since an interface has one recogniser. |
| KubeAI | a `Model` custom resource; pods and the `/openai/v1` proxy belong to the KubeAI operator | not applicable | – | Core does not create the pod, so it cannot put a gateway in it. KubeAI is itself the proxy. |

Warm-up is set per engine (decision D11): on by default only where the engine loads the
model lazily, which is Ollama in this list; off for vLLM, SGLang and TEI, which are
expected to load before they listen. A run can override either way.

vLLM is the first runtime to adopt the interface; SGLang, TEI and Ollama follow once it
is stable (decision D7).

What Core changes per engine:

1. Mount the layer and make `dhgateway run` the container command; the engine command and
   arguments move into `workload.command`.
2. Bind the engine to `127.0.0.1` on an internal port; the `openai` interface takes the
   port the service exposes today, so advertised URLs and feature lists do not change.
3. Point container probes at `:8082` (`/startup`, `/ready`, `/live`) and fill
   `readiness.models` with the served names. Core's Java sources define no probes for
   these pods today, so this adds a readiness signal that does not exist now.

What does not change: images, model download, arguments passed by users, security
context (the gateway is a static binary and runs as any user), `/metrics` scraping (the
path is relayed).

Limits of the fit:

- Engine-native APIs are relayed but not understood: no model or token attributes for
  Ollama's `/api/*` or TEI's `/embed`. Core advertises only `/v1` for these runtimes.
- Token usage in streams depends on the engine and the client (W22). Where an engine has
  a server option to always include usage, Core can set it; the gateway still does not
  rewrite anything.
- Endpoint paths and health routes above are to be confirmed against the engine versions
  pinned in phase 5.

#### 6.7.3 Tensors of the `openinference` interface

A tensor has three forms in the protocol: JSON (REST), typed contents and raw contents
(gRPC). A function takes and gives the JSON form, whatever the client spoke; a workload
that takes tensors (`TensorInvoker`) gets them packed, in the raw layout.

| Datatype | JSON element | Typed contents | Raw element | In Python |
|---|---|---|---|---|
| `BOOL` | `true`, `false` | `bool_contents` | 1 byte | `bool` |
| `INT8`, `INT16`, `INT32` | integer | `int_contents` | 1, 2, 4 bytes | `int` |
| `INT64` | integer, every digit | `int64_contents` | 8 bytes | `int` |
| `UINT8`, `UINT16`, `UINT32` | integer | `uint_contents` | 1, 2, 4 bytes | `int` |
| `UINT64` | integer, every digit | `uint64_contents` | 8 bytes | `int` |
| `FP16`, `BF16` | number | none: raw only | 2 bytes | `float` |
| `FP32`, `FP64` | number | `fp32_contents`, `fp64_contents` | 4, 8 bytes | `float` |
| `BYTES` | string | `bytes_contents` | 4-byte length, then the bytes | `str` |

Raw contents are little-endian and row-major. The rules, each with its tests
([datatypes_test.go](../../pkg/iface/openinference/datatypes_test.go) for the
conversions, [e2e_tensors_test.go](../../cmd/dhgateway/e2e_tensors_test.go) for what a
Python function holds, [test_tensors.py](../../py/tests/test_tensors.py) for the worker):

- **Nothing changes on the way.** A tensor that goes in binary, through a function as
  JSON and back out in binary has the same bytes, in every datatype. Integers keep every
  digit, beyond what a double holds.
- **Floats the gateway writes are floats.** A float that came in binary is written with
  the fewest digits that name it at its width (`0.1` for the FP32 nearest to 0.1) and
  always with a fraction or an exponent (`2.0`, `-0.0`), so Python reads a `float`.
  Over REST the gateway does not rewrite the data: a function reads what the client
  wrote, and an integer written into a float tensor is an `int` in Python.
- **Values that are not finite** have no JSON number. In the JSON form they are the
  strings `"NaN"`, `"Infinity"` and `"-Infinity"`: a REST client may send them, and a
  function may answer them. Python's `json` writes the bare words `NaN`, `Infinity` and
  `-Infinity` instead, which are not JSON: an answer of a function is read with them
  too. A gRPC client gets the values. A gRPC request with such a value for a function is
  refused (`INVALID_ARGUMENT`), as today.
- **`BYTES`** are strings in the JSON form: the text when every element is UTF-8,
  otherwise base64 for every element, marked with the tensor parameter
  `"content_type": "base64"`. The binary forms carry the bytes, and the mark is dropped.
- **Shapes.** The elements must be as many as the shape says. `[]` is a scalar, whose
  data may be the bare element; a dimension of 0 is an empty tensor. JSON data may be
  flat or nested, and the nesting need not be that of the shape, but it must be regular:
  `[[1,2,3],[4]]` is refused. An answer without a shape gets the shape of its data.
- **What is not of its datatype is refused**, in a request (400, `INVALID_ARGUMENT`) as
  in an answer of a function (500, `INTERNAL`): a value outside the range, a fraction
  for an integer, a number for a boolean, a string for a number, a datatype that is not
  one of the fourteen upper-case names. The error names the tensor and the element.
  A float too large for a narrower datatype becomes infinity, as in any narrowing.
- **A workload that takes tensors** gets the same checks before it is called: a
  datatype of the protocol, whole elements, as many as the shape says. A TVM model takes
  the ten numeric datatypes of 8 to 64 bits (not `BOOL`, `FP16`, `BF16`, `BYTES`), each
  matching its metadata, and no value that is not finite.
- **numpy** objects are not JSON: a function answers `array.tolist()`.
  `numpy.asarray(data, dtype=...)` reads every datatype, the three names included.

Four of these rules differ from today's trigger: floats are written as floats (today
`2`), the bare words of Python are read in an answer (today a 500), nesting must be
regular (today only the count is checked), and an unknown REST path answers the JSON
error of the protocol.

#### 6.7.4 `mjpeg`, `rtsp`, `websocket` and the sinks

`mjpeg` and `rtsp` read a live source; `websocket` takes what its clients send at their
own pace. None of the three may make its source wait for the function, and none answers
a caller that could be told "busy". They share one mechanism, in `pkg/iface/media`.

**The latest-item buffer**

- An interface keeps as many items with the workload as the workload takes calls:
  `workers × concurrency`, or `maxInFlight` when it is set. `websocket` keeps one for
  each client.
- An item that arrives while all of them are busy waits in a slot of one. A newer item
  replaces it, and the older one is counted in `dh.events.dropped`. Offering an item
  never blocks: a camera is not slowed down by a slow function, and the function is
  always given the latest frame, not the oldest one of a queue.
- The pipeline is asked with `TryInvoke`. When it has no capacity, because another
  interface is using the workload, the item goes back to the slot and is offered again
  after 250 ms, unless a newer one has arrived by then. Being told "busy" is not an
  error in the telemetry of the gateway (section 6.5).
- Answers are delivered in the order of the items, also when several workers process
  them at the same time. Delivery is one answer at a time: a slow sink holds back the
  taking of new items, so frames are replaced in the slot and nothing queues behind it.
- An answer goes to the sink, or back to the WebSocket client, when its status is below
  400. A call that failed and an answer with an error status are logged, at most one
  line every 5 s for each interface, and nothing is sent. A sink is not sent an answer
  without a body.

**What a function is given**

| Interface | Body | Content type, method | Fields |
|---|---|---|---|
| `mjpeg` | one JPEG frame, as the camera sent it | `image/jpeg`, no method; `url` and `path` are the stream | `frame_num` (counted over all frames, also those `processing_factor` skips), `url`, `timestamp` |
| `rtsp`, audio | the latest window of samples, little-endian | `application/octet-stream`, `rtsp` | `url`, `media_type`, and for linear PCM `sample_rate`, `channels`, `bit_depth` |
| `rtsp`, video, `video_output: jpeg` | the latest frame as a JPEG: an MJPEG frame as it came, an H.264 frame decoded and encoded at quality 80 | `image/jpeg`, `rtsp` | `url`, `media_type`, `width`, `height` |
| `rtsp`, video, `video_output: h264` | the H.264 of the stream, not decoded: Annex B from the latest key frame, with the SPS and PPS before it, up to the latest frame | `video/h264`, `rtsp` | `url`, `media_type`, `frames`, `group` (a number that changes at every key frame), and `width`, `height` when the SPS gives them |
| `websocket` | the latest message of a client or, with `is_stream`, the latest window of the bytes it sent | `application/octet-stream`, `websocket` | `connection`, which names the client |

The window (`chunk_bytes`, `max_bytes`, `trim_bytes`) is the one of today: the stream is
taken in chunks, the window holds the latest ones up to `max_bytes`, and it is due at
the next `processing_interval` whenever a new chunk has arrived. The URL of a stream is
given without its password, in events as in logs and telemetry.

**Sources**

- Both readers connect in the background and connect again 5 s after a stream ends or
  cannot be reached. A camera that is not there yet does not fail the start of the
  gateway, which would load the function again at every attempt.
- A stream that stays open and sends nothing is given up too, and connected to again:
  `mjpeg` after `idle_timeout` seconds without a frame (default 30, 0 for never), `rtsp`
  after the read timeout of its library (10 s). A camera that hangs, or a proxy that
  holds its end of the connection, does not leave the function idle.
- `rtsp` sets up only the media it was asked for: the audio of a camera does not get
  the packets of its video. Audio that is linear PCM is depacketized and turned
  little-endian; any other audio format is given as its packets carry it.
- `rtsp` video is one video track of the stream: with `video_output: jpeg`, MJPEG if
  the stream has it, else H.264; with `video_output: h264`, H.264. Only that track is
  set up.
- MJPEG (RFC 2435) is depacketized into a JPEG, given as it is: no codec library, in
  any build.
- H.264 as JPEG frames is decoded with OpenH264, which needs a gateway built with cgo
  and the `openh264` tag. Every frame is decoded; at each interval the latest one is
  encoded as a JPEG. A gateway built without it cannot know before a session whether
  a camera sends MJPEG or H.264, so it accepts the configuration. A session with H.264
  then ends with an error that names `video_output: h264` and the build tag. This is
  not a stream that went away, and trying again does not help: the error is logged
  once, at error level, and the stream is looked at again every minute, for a camera
  that changes what it sends. The gateway stays ready meanwhile and the function is
  never called: the log is where this shows.
- H.264 with `video_output: h264` is not decoded: the NAL units are taken out of their
  packets and written as Annex B. The interface keeps the group from the latest key
  frame (an IDR, or a recovery point that needs no further frame) and gives it whenever
  a frame was added, so that every event decodes on its own, whatever the function saw
  before, and its last picture is the latest frame. The latest parameter sets, of the
  description or of the stream, are written before a key frame that does not carry
  both, the SPS first. Units without a picture are not a frame. A group holds at most
  32 MiB; frames past it wait for the next key frame. The operation of the calls is
  `segment`.
- Each event of `video_output: h264` repeats its group from the key frame, so a
  function that decodes each event on its own decodes half a group on average for
  every event. The `group` field lets a function keep its decoder instead: while the
  number is unchanged, an event is the one before it with frames added at its end, and
  the function gives its decoder only what it has not given it yet. The gateway does
  not say where the new frames begin: an event can be replaced by a newer one before
  it reaches the function, so only the function knows what it has seen. A kept decoder
  cannot be flushed, so on a stream with B-frames it is behind the latest frame by the
  pictures it holds back to reorder, and has none for the first events of a group.
  Only decoding each event on its own gives the latest frame there. This is the
  function's choice, and the README says so next to its examples.
- Both H.264 paths start at a key frame and need a stream that has them periodically.
  A stream that only refreshes gradually (intra refresh) has no key frame after its
  first: joined later it gives nothing, and joined at the start its group fills and
  the events stop. Neither is supported. The interface logs a warning when it has
  waited 10 s for a key frame, and again every minute while it waits, so that a
  function that is never called has a reason in the log.
- `mjpeg` reads `multipart/x-mixed-replace`: a part with a `Content-Length` by its
  length, a part without one up to the next boundary. A frame may be at most 32 MiB.
- A frame of H.264 may have an odd width or height: its colour planes are then half the
  size rounded up, in the decoder as in the JPEG.

**`websocket`**

- Clients connect to `/ws`. Each client has its own window, or its own latest message,
  and the answer to what it sent goes back to it as one message: text when the body is
  UTF-8, binary otherwise. The answers of one client keep the order of what it sent.
- At most `max_clients` are connected at the same time; one more is answered 503. The
  default is the number of calls the workload takes (`workers × concurrency`), which is
  what the number of workers of the trigger meant before.
- A client that leaves cancels its call. At shutdown the port closes, the answers under
  way are sent, and the clients get a close frame with status 1001 (going away).
- Each client is pinged every 30 s. One that shows no sign of life for 10 s after a
  ping, neither a pong nor a message, is taken for gone: its connection is closed and
  its place is free. Without this a client that vanished behind an ingress, which keeps
  its own end of the connection open, would hold its place, and with the default of one
  place every other client would be answered 503.
- A message may be at most 63 MiB, what one event holds.

**Sinks** (`pkg/sink`)

| Kind | What it does with an answer |
|---|---|
| `mjpeg` | serves it as one frame of an MJPEG stream to every client connected to `port` and `path` |
| `rtsp` | serves it over RTSP on `port` and `path`: a JPEG as MJPEG video, or 16-bit PCM as audio |
| `websocket` | sends it as one message on a connection the gateway keeps open to `url` |
| `webhook` | sends it as the body of an HTTP request to `url`, with `maxRetries` further attempts |

The attributes are those of today, next to `kind`. A sink that listens fails the start of
the gateway when its port is taken. One that connects does not fail it when its
destination is not there yet: the `websocket` sink tries again every 5 s and refuses what
it is given meanwhile.

The `rtsp` sink has one more attribute, `rtp_port`: the UDP port it sends RTP from to
clients that ask for the UDP transport, with RTCP on the next one. It is even, 8000 by
default as today, and 0 serves over TCP only, inside the RTSP connection, which is what
passes a Kubernetes Service. Two `rtsp` sinks in one gateway need different ones; the
error of a port that is taken names the attribute.

**Differences from today's triggers and sinks**

- A function that is slower than its source is given the latest item. Today the MJPEG
  reader waits for the function, frames queue in the connection to the camera, and the
  function falls further and further behind.
- `workers` count for media: that many frames are processed at the same time, and their
  answers keep their order. Today one frame is processed at a time whatever the trigger
  is given.
- An RTSP session that ends is opened again. Today nothing happens after it, and the
  function stays idle until the pod is restarted.
- A stream with audio and video gives the audio interface its audio only. Today the
  packets of the video are mixed into the window.
- The frames of RTSP video are `image/jpeg` (today `application/octet-stream`), and
  events carry the fields of the table above (today `rtsp` and `websocket` have none).
- WebSocket: a window and answers for each client (today one window for all clients,
  and every answer to the last one that connected); an answer that is not text is a
  binary message (today always a text frame, which clients refuse).
- Sinks are not sent an error of the function nor an empty answer (today an explicit
  error status is sent, and `mjpeg` sends empty ones).
- The `rtsp` sink gives its packets the time of their frame and sends audio in network
  byte order. Today the time never advances, so a player such as ffmpeg stops after the
  first frames, and little-endian samples go out as they are, which a client hears as
  noise.
- The `websocket` sink reads its connection: it answers the pings of its destination
  and sees it close. Today a destination that pings, as Python's `websockets` does by
  default, drops the connection every 40 s or so, and what is written until the next
  attempt is lost.
- The retries of the `webhook` sink end when the gateway stops; the `mjpeg` sink reports
  a taken port at the start (today in the log only).
- `processing_interval` must be at least 1 (0 stops today's processor) and `trim_bytes`
  between 1 and `max_bytes` (today 0 lets the window grow without end).
- An MJPEG stream that stalls is connected to again (today it is waited for without
  end), and a WebSocket client that vanished loses its place (today it keeps it).
- The UDP ports of the `rtsp` sink can be set (today 8000 and 8001 are fixed, so two
  such sinks cannot start). The sink reads the size of a frame from its header and
  decodes only a frame it has to crop (today every frame).
- H.264 frames of an odd width or height keep their colour (today the planes are
  misaligned and the JPEG is skewed, without an error).

### 6.8 Lifecycle

Service start:

1. Load and validate config; fail fast (exit 125).
2. Start the health server (not ready).
3. Run the prepare step, if any (failure: exit 126).
4. Start managed workloads; wait for the workload gates of section 6.6.7 (`initTimeout`,
   default none).
5. Start interfaces. Mark ready.

Service stop (signal):

1. Mark not ready; interfaces stop accepting new work.
2. Wait for in-flight calls, bounded by `drainTimeout` (default 20 s). An upgraded
   connection that an interface relays, such as a `/realtime` session, is a call in
   flight: it is waited for, and cut when the time is over.
3. Stop managed workloads (`stop` frame or SIGTERM; SIGKILL after 5 s).
4. Flush telemetry (2 s). Exit.

Job: load config, start the workload, wait, flush telemetry, exit with its code
(section 6.6.5).

### 6.9 Configuration reference

```yaml
version: 1
name: my-function                     # optional; default for OTel service.name

workload:
  kind: python | worker | server | command | tvm

  # python
  handler: handler:handler            # module:function
  workers: 1                          # processes
  concurrency: 1                      # calls in flight per process
  preload: false

  # worker, server, command: the process to start (optional for worker and server)
  command: ["/app/server", "--port", "9090"]

  # managed workloads: a command run to completion before the workload starts
  prepare: {command: ["/bin/bash", "prepare.sh"], timeout: 0s}

  # worker, when not started by the gateway
  address: unix:///run/worker.sock    # or tcp://127.0.0.1:7000

  # server: where it listens
  http: http://127.0.0.1:9090         # or unix:///run/server.sock
  grpc: 127.0.0.1:9001

  # admission and deadlines, for every kind except command
  maxInFlight: 0                      # default: workers × concurrency (python, worker); 0 = unlimited
  queueTimeout: 10s
  timeout: 0s                         # per call; 0 = none
  initTimeout: 0s
  stallTimeout: 20s                   # python, worker: no progress of a write for this long; 0 = never
  readiness:                          # section 6.6.7
    httpGet: /health
    models: [my-model]
    warmup: {path: /v1/chat/completions, body: {...}, timeout: 5m}
    period: 1s
    timeout: 1s
    failureThreshold: 3
  restart: always | never             # managed services; default by kind (section 6.6.6)
  allowRemote: false                  # addresses must be loopback or Unix sockets

interfaces:
  - kind: job | http | openai | openinference | extproc | websocket | rtsp | mjpeg
    name: default                     # optional; default is the kind
    # interface attributes at this level, for example:
    port: 8080
    maxBodySize: 4Mi

health: {address: ":8082"}
metrics: {prometheus: false}          # opt-in scrape endpoint on the health port
log: {level: info, accessLog: false}
drainTimeout: 20s
```

- `tvm` takes `modelDir` and `numThreads`, which default to today's `TVM_MODEL_DIR` and
  `TVM_NUM_THREADS` environment variables, and `workers`, the copies of the model
  (default 1). Each copy runs one inference at a time, so `maxInFlight` defaults to
  `workers`.
- With an `openinference` interface `queueTimeout` defaults to 60s instead of 10s: an
  inference may take long, and clients of a model server queue for it today.
- `extproc` requires `type` and `port`. `processingOptions`, when given, replace the
  defaults as a whole: an option left out is off.
- A `sink` is flattened like an interface: its attributes sit next to `kind`.
- `websocket` requires `websocket_addr`; `max_clients` is optional (section 6.7.4).
  `rtsp` requires `rtsp_url` and `mjpeg` requires `url`; `mjpeg` takes `idle_timeout`
  and the `rtsp` sink `rtp_port`. `rtsp` with `media_type: video` needs a gateway built
  with the `openh264` tag.
- The schema is [pkg/config/dh-gateway.schema.json](../../pkg/config/dh-gateway.schema.json).
  It is normative where it differs from the excerpt above, and it also encodes the
  support matrix of section 6.2.
- Unknown keys, unknown kinds and unsupported interface × workload combinations fail at
  startup with exit 125. `dhgateway validate` runs the same checks without starting
  anything, for use in Core's tests.
- Environment overrides for standalone use: `DH_CONFIG`, `DH_HANDLER`, `DH_UPSTREAM`,
  `DH_HTTP_PORT`, `DH_WORKERS`, `DH_HEALTH_ADDR`, `DH_LOG_LEVEL`, `DH_METRICS_PROMETHEUS`,
  `DH_PYTHON`. The log level also reaches the Python processes.
- With no config file: `DH_HANDLER` set starts a Python function on an `http` interface;
  `DH_UPSTREAM` set starts a pass-through `http` interface. With a file whose workload
  is a `server`, `DH_UPSTREAM` replaces `workload.http`. The address is held to the same
  rule as in a file: loopback or a Unix socket, unless the file has `allowRemote`.

### 6.10 Health, telemetry, logging

**Health (`:8082`)**

| Path | Answer |
|---|---|
| `GET /startup`, `GET /ready`, `GET /live` | the readiness gates of section 6.6.7, with a JSON body that names the gate that is pending |
| `GET /metrics` | Prometheus text, only when enabled with `metrics.prometheus: true` or `DH_METRICS_PROMETHEUS=true` (decision D10). OTLP stays the default export. |

`dhgateway healthcheck` performs the probe and exits 0 or 1; it replaces `uhttpc`.

**Telemetry**

- OpenTelemetry Go SDK, configured only through the standard `OTEL_*` variables. Off when
  no exporter is configured.
- Resource: `service.name` (from `OTEL_SERVICE_NAME`, else `name`), `dh.project`,
  `dh.run.id`. Instrumentation scope: `digitalhub.serverless.gateway`.
- One server span per call on either path, named by `Call.Operation`, with semantic
  conventions per interface (`http.server`, `rpc.server`, GenAI for `openai`,
  messaging-style for media). One span per job run.
- Incoming trace context is honoured and always propagated to the workload: the
  `traceparent` field of worker frames, the `traceparent` header for HTTP and gRPC, the
  `TRACEPARENT` environment variable for jobs. A workload that is instrumented itself
  produces child spans.
- Metrics:

| Metric | Type |
|---|---|
| `http.server.request.duration`, `rpc.server.duration` | histogram |
| `http.server.active_requests` | up-down counter |
| `http.server.request.body.size`, `http.server.response.body.size` | histogram |
| `gen_ai.server.request.duration`, `gen_ai.server.time_to_first_token`, `gen_ai.server.time_per_output_token` | histogram (`openai`) |
| token usage by `gen_ai.token.type` | histogram (`openai`); metric name as in the pinned convention |
| `dh.gateway.upstream.duration` | histogram, time spent in the workload |
| `dh.gateway.wait.duration` | histogram, time waiting for admission |
| `dh.gateway.rejected` | counter, by reason (`busy`, `timeout`, `upstream`, `shutdown`, `too_large`) |
| `dh.gateway.observe.skipped` | counter, bodies that could not be observed |
| `dh.websocket.messages`, `dh.websocket.message.bytes` | counters, by direction: the messages of relayed WebSocket connections (`websocket` in front of a server, `/realtime` of `openai`) |
| `dh.extproc.messages` | counter, by direction and phase: the messages of relayed external processor streams |
| `dh.events.dropped` | counter, media frames dropped: replaced by a newer one before the workload could take them |
| `dh.job.duration` | histogram, with the exit code |
| `dh.workload.restarts` | counter |
| `dh.workload.ready` | gauge |
| `dh.workload.startup.duration` | histogram, time to pass each readiness gate |

- Python: nothing to call and nothing shipped. The spans and metrics of a call come from
  the gateway; the `observable_executor.py` helper of today's layer is not carried over.
  A function that has the OpenTelemetry API installed gets the gateway's span as the
  parent of its own.

**Logging**

- Gateway: `log/slog` JSON on stdout. One access-log line per call (level debug by
  default, info with `log.accessLog: true`).
- Python worker: JSON on stdout with the same keys plus `worker_id`, `trace_id`,
  `span_id`. Logs do not travel over the socket.
- Other workloads: their output is passed through unchanged.

### 6.11 Images and deployment topologies

Images:

- `Dockerfile.handler` and `Dockerfile.layer` drop the Nuclio `onbuild` and `uhttpc`
  stages and the `nuclio.txt` requirements.
- The layer has the layout of section 4.1. The full image places the same tree at the
  same path, so one config works for both.
- `HEALTHCHECK CMD <root>/bin/dhgateway healthcheck`.
- Same user (8877).

Two things the gateway does need cgo and a native library, and are left out of the
default, static build. Each is a build tag. A gateway built without `tvm` refuses a
`tvm` workload at startup, with exit 125. One built without `openh264` accepts video,
because what a camera sends is known only in a session (section 6.7.4):

| Build tag | What it adds | Which image has it |
|---|---|---|
| none | – | the layer (`Dockerfile.layer`), whose gateway is mounted into images of any base and so stays a static binary; the full image (`Dockerfile.handler`) as it is published |
| `openh264` | H.264 given as JPEG frames by `rtsp` (`video_output: jpeg`), with libopenh264 | no published image. The full image built with `--build-arg WITH_OPENH264=true`: it owns its base, and build stage and image share one Debian release |
| `tvm`, and `cuda` with it | the `tvm` workload, with the TVM runtime | the TVM images (`images/tvm`), which hold nothing else |

The H.264 decoder is opt-in at build time, as it is today, because of the patents on the
codec and not because of the code: an image with a distribution's OpenH264 distributes a
decoder that Cisco's licence for its own binaries does not cover
([docs/openh264.md](../openh264.md)). So one configuration works for the layer and the
full image. Both read MJPEG over RTSP, and H.264 undecoded with `video_output: h264`;
neither gives H.264 as JPEG frames unless the full image was built for it.

`Dockerfile.cgo` is the image these builds are tested in: the Go toolchain, the
TVM runtime compiled from the pinned release, compiled test models and OpenH264
([test/cgo](../../test/cgo/README.md)). It is a development tool and is not published.

Topologies:

| Topology | How | Needs |
|---|---|---|
| **T1. Managed child, same container** (default) | The gateway is the container's main process and starts the workload. Delivered as the full image or as the layer volume mounted into any image. | For other Core runtimes: mount the layer and put the gateway in front of the command. |
| **T2. Sidecar** (supported, decision D9) | Gateway and workload in separate containers of the same pod; the workload is external to the gateway. Services only. | Core emits two containers. For images that cannot take a mounted layer or a changed command. |
| **T3. Bypass** | No gateway; the workload is exposed directly. | – The right choice when a mesh already provides the common functions, or on the most latency-critical paths. |

**Sidecar (T2) in detail**

- **Scope.** Services with a `server` workload (pass-through) or an external `worker`.
  Python functions stay in T1: the gateway has to start their workers. Jobs are not
  run in T2: a job is "start a process and wait for it", which the gateway cannot do for
  another container, so a job container runs on its own.
- **Network.** Containers of a pod share the loopback interface. The workload binds
  `127.0.0.1:<port>` and is not reachable from outside the pod; the Service targets the
  gateway's port. A Unix socket on a shared `emptyDir` is the alternative.
- **Image.** The gateway is a static binary, so the layer image itself can be run as the
  sidecar container (`<root>/bin/dhgateway run`), with the config file mounted from Core.
- **Readiness.** The gates of section 6.6.7 work unchanged: `workload.started` means "the
  connection is established". The pod's readiness is the gateway container's `/ready`.
- **What T2 does not give.** The gateway does not start, restart or signal the workload,
  does not propagate its exit code and does not see its output. Kubernetes restarts the
  workload container; the gateway reports not ready until its checks pass again.
- **Start and stop order.** Neither is guaranteed between two ordinary containers. At
  start the gates cover it. At stop both receive SIGTERM together: the gateway stops
  accepting and drains, and in-flight calls end well only if the workload also finishes
  them before exiting. Declaring the gateway as a native sidecar (Kubernetes 1.29 or
  later) makes it start first and stop last; it is optional.

## 7. Design review

### 7.1 Strong points

| # | Strength | Why it matters |
|---|---|---|
| S1 | Common functions implemented once | Uniform traces, metrics, health and error semantics for Python functions, containers and model servers. Workloads need no OTel SDK. Platform dashboards and autoscaling can rely on one metric set. |
| S2 | Protocol adaptation done once | OpenInference gRPC and REST, ext_proc phases and media streams are implemented in the gateway. A workload can be a ten-line Python function. |
| S3 | Existing servers become first-class | KServe-style model servers, OpenAI-compatible LLM servers, the Rust TVM runtime or a custom container run unchanged behind pass-through and gain the common functions. Core's `container` and model-serving runtimes could reuse the same gateway. |
| S4 | Small, explicit workload contract | Two ways to reach a service workload: the worker protocol for events, pass-through for servers. The Python worker is a reference implementation with its own tests; interfaces are tested against a fake workload. |
| S5 | Isolation | User code is out of the gateway process. A crash is reported as 502 and the workload restarted; the gateway keeps answering health while a model loads. |
| S6 | Efficiency where it counts | Raw bodies on the Python path, multiplexed requests, one worker pool, no per-request telemetry in Python, typed tensors for TVM, frame relay without decoding for gRPC pass-through. |
| S7 | Clean contract with Core | One config file with a schema and a `validate` command, a relocatable layer, a worker with nothing to install, no inherited names. |
| S8 | Incremental | The capability interfaces let the replacement of today's processor ship first (event path, Python) and pass-through arrive later with no rework. |
| S9 | Jobs are trivial | Start a process, wait, exit with its code. No pool, socket, event, completion message or delay. The failure modes of a job are those of a process. |
| S10 | LLM serving without an API to maintain | `openai` relays every path and only observes. New endpoints work without a gateway release; GenAI telemetry comes without touching the server. |

### 7.2 Weak points and mitigations

| # | Weakness | Impact | Mitigation |
|---|---|---|---|
| W1 | **Overlap with existing proxies.** In pass-through the gateway does what Envoy, a mesh, an LLM gateway or OTel auto-instrumentation already do. | Risk of maintaining an under-featured proxy; pressure to add routing, TLS, auth, retries, token quotas. | Hard scope limit (section 2 non-goals): one upstream, same pod, protocol-aware only for the listed interfaces. Bypass topology (T3) is a supported choice. New common functions need a design note showing they cannot live in the platform's ingress or mesh. |
| W2 | **Extra hop in pass-through.** | Added latency, CPU and copies; worst for large tensors, token streams and ext_proc, which is already a hop from Envoy. | No decoding and no buffering on the stream path; gRPC frames relayed with a pass-through codec; Unix sockets to the workload; kept-alive connections. Overhead budget as acceptance criteria (section 10). T3 for paths that cannot afford it. |
| W3 | **Transparency is leaky.** HTTP (hop-by-hop headers, `100-continue`, trailers, upgrades, SSE flushing, HTTP/1.1 vs 2) and gRPC (deadlines, metadata, trailers, compression, max message size, keepalive, health, reflection) have many edge cases. | Bugs that users see as "the platform broke my service". | Use proven building blocks (`httputil.ReverseProxy`, the `UnknownServiceHandler` relay pattern) instead of custom parsing. A conformance suite per protocol runs the same client against the workload directly and through the gateway and compares results (section 10). The gateway never answers a relayed route itself. |
| W4 | **Several paths and a growing matrix.** Event path, stream path, run to completion; 8 interfaces × 5 workload kinds, less the event-to-server combinations that were excluded (D5). | Combinatorial tests; subtle differences between paths. | One mandatory interface plus optional capabilities; one pipeline for both call paths. A published support matrix (section 6.2); unsupported combinations fail at startup. A shared contract test suite runs against every binding with a reference echo workload. Combinations are added only with a named use case. |
| W5 | **Outside-in telemetry.** The gateway sees calls, not what happens inside the workload. Semantic attributes need decoding. A workload that is also instrumented reports the same metrics. | Less detail than in-process instrumentation; possible double counting. | Trace context is always propagated, so workload spans nest under the gateway span. Cheap partial reading (path, RPC name, leading protobuf fields, top-level JSON keys). Gateway metrics carry their own instrumentation scope and `dh.gateway.*` names for what is gateway-specific. |
| W6 | **Readiness is two things.** Gateway up does not mean workload ready. | Traffic to a workload that is still loading; wrong probe config. | Readiness is a list of named gates (section 6.6.7): Python is ready only after `init_context` returned in every worker, an OpenAI server only when its models are listed and, optionally, a warm-up request was answered. Ports open after the gates. `/ready` names the gate that is pending. |
| W7 | **Lifecycle coupling.** As a parent (T1) the gateway has init duties and shares the container's memory limit; as a sidecar (T2) start and stop order are not guaranteed, the gateway cannot manage the workload, and Core must emit two containers. | Zombie processes, lost exit codes, the gateway killed with the workload on OOM, calls cut at shutdown in T2. | T1 is the default: signal forwarding, child subreaper, exit-code propagation implemented once in `pkg/supervisor` and shared by services and jobs. Bounded gateway memory (no buffering on the stream path, capped frames, `GOMEMLIMIT`). T2 is limited to services with an external workload; readiness gates cover the start order, and a native sidecar declaration is available where the stop order matters (section 6.11). |
| W8 | **Back-pressure can fight the workload.** A concurrency limit in front of a server that batches lowers its throughput. | Slower LLM and model servers. | Limits default to unlimited for `server` workloads; on only for the Python pool, where they map to real capacity. In-flight and wait metrics make the effect visible. |
| W9 | **Uneven abstraction.** `rtsp` and `mjpeg` are source adapters, `job` is a lifecycle, the others are proxies. | A model that promises more than it delivers. | The matrix states it explicitly. Media interfaces support the event path only. `job` is defined as run to completion and uses neither the pipeline nor a binding protocol. |
| W10 | **In-process TVM breaks the "gateway only relays" rule.** cgo, shared crash domain, GPU libraries in the gateway image, separate build matrix. | A TVM fault takes the gateway down; more image variants. | TVM stays behind a build tag and the same `Workload` interface, so the generic gateway is unaffected. The out-of-process alternative (Rust runtime, pass-through) works with no extra code. Benchmarks decide the default per target (edge and ARM32 favour in-process). |
| W11 | **A new config schema to get right.** `workload`, `interfaces`, probes, addresses, limits. | Drift between Core and the gateway; misconfiguration. | Strict defaults so the common cases are three lines. Published JSON schema, `dhgateway validate` in Core's tests, precise startup errors, a `version` field for later evolution, loopback-only addresses unless opted out. |
| W12 | **A public worker protocol must be kept stable.** External implementers and version skew between gateway and worker. | Breaking changes become costly. | Version in `hello`/`ready`, unknown keys ignored, a conformance test for workers. Only the Python worker is supported by us; it ships in the same layer as the gateway, so the two cannot skew. |
| W13 | **Blast radius.** Every workload kind depends on one component. | A gateway bug affects all runtimes. | Small core, high coverage on pipeline and supervisor, behaviour tests recorded from today's processor, images pinned per Core version, T3 as an escape. |
| W14 | **Security surface.** The gateway parses untrusted input and can start commands and dial addresses from config. | Misconfiguration could expose or reach unintended endpoints. | Config comes from Core only. Loopback and Unix-socket addresses by default; no TLS termination and no credentials handled; credential headers never logged; Unix sockets created 0600 in a private directory; no privilege changes. |
| W15 | **Scope and schedule.** The generalization could delay the original goal. | The current processor stays longer. | Phases 0–4 deliver the replacement with today's features only; pass-through and `openai` are later, additive phases (section 9). The interfaces of sections 6.4 and 6.5 are fixed in phase 0 so later phases add code without changing earlier work. |
| W16 | **User code that depends on Nuclio** (`from nuclio_sdk import …` at run time, `call_function`). | Breakage on upgrade. | Decided as a clean break (D2): no alias is shipped. Run-time imports exist (one Core template, this repository's test handlers, at least one user function), so the release notes give the one-line fix: import from `dhserverless`, or add `nuclio-sdk` to the function's requirements, which works because responses are accepted by shape. The failure is an `ImportError` at start, reported through the `workload.initialized` gate and exit code 2, not a silent misbehaviour. `call_function` raises a clear `NotImplementedError`. |
| W17 | **`fork` after init** breaks CUDA and background threads. | Crashes with `preload`. | Opt-in, `after_fork` hook, documented. |
| W18 | **A sync Python handler ignores cancellation** and holds a slot. | Capacity lost after client timeouts. | Opt-in `abandonTimeout` recycles the process; metric for abandoned calls. |
| W19 | **Clean break with Core.** No compatibility with the old config and paths: a new image does not run under an old Core and the reverse. | Coordinated release; no mixed operation or gradual rollout per function. | Core selects the serverless image and layer version in its own configuration, so the switch can be made in one Core release. Old images keep working with old Core versions. The contract of section 4 is agreed and frozen in phase 0; `dhgateway validate` and Core end-to-end tests gate the switch. |
| W20 | **The OpenAI API is a vendor-defined, moving target**, and compatible servers diverge from it. | A gateway that knows the API lags behind and rejects or mangles requests. | Relay everything; recognition is a table that only affects telemetry. Unknown paths are generic HTTP. Conformance tests use the official client against real servers, directly and through the gateway. |
| W21 | **Observing bodies is not free and not always possible.** Top-level JSON scan on large multimodal prompts; compressed bodies; multipart. | CPU on the relay path; missing attributes. | The scanner does not decode values and keeps no copy; cost measured in section 10 with a budget. `observe: route` turns body observation off per interface. Compressed bodies are skipped and counted. |
| W22 | **Token usage is absent from streams unless the client asks.** | Incomplete usage metrics, exactly for the most common call. | Stated in the documentation; no silent request rewriting. An opt-in rewrite is deferred until real usage shows how often counts are missing (D6). Time to first token and durations are always available. |
| W23 | **Prompts, completions and API keys pass through the gateway.** | Leak through logs or traces. | Credential headers are never recorded. Content capture is opt-in, capped, and off by default. Access logs contain no bodies and no query strings for this interface. |

### 7.3 Assessment

The generalization is sound if the gateway stays small. Its value is highest where it
adapts a protocol (S2) or where the workload has no telemetry of its own (S1, S3, S10). It
is lowest for a well-instrumented server behind an existing mesh, where T3 is the honest
answer. The two points that most need discipline are W1 (scope) and W3 (transparency):
both are addressed by not writing protocol code that proven libraries already provide,
and by measuring pass-through against a direct connection in CI. The `openai` interface
is where W1 will be tested first, because every LLM gateway feature is a plausible
request; the non-goals of section 2 are the answer. Dropping compatibility with the current configuration and paths removes
shims from the design and makes jobs simple, at the price of a coordinated release with
Core (W19).

## 8. Changes from today

| Area | Today | Gateway | Core change |
|---|---|---|---|
| Binary | `/opt/nuclio/processor --config … --platform-config …` | `<root>/bin/dhgateway run --config …` as the container command | container command, mount path |
| Layer | `/opt/nuclio/{processor, uv/, whl/, requirements/nuclio.txt, requirements/common.txt, py files}` | section 4.1; no worker requirements | requirements list passed to the launcher |
| Launcher | `entrypoint.sh` installs requirements, then starts the processor | the gateway starts first and runs the script as `workload.prepare` | script no longer starts the gateway; exports its environment through `DH_PREPARE_ENV` |
| Config | `function.yaml`, Nuclio schema (`spec.runtime`, `spec.handler`, `spec.triggers.<name>.attributes`), separate platform config | one file, section 6.9 | new builder and spec classes replacing the Nuclio ones |
| Workers | `maxWorkers` per trigger, `workerAvailabilityTimeoutMilliseconds` | `workload.workers`, `queueTimeout`, one pool. `workers` is honoured, unlike `maxWorkers` today: writing 2 doubles the Python processes and their memory compared with what runs now | Core emits `workers: 1`, today's real footprint (decision D13) |
| Job | trigger with an event whose body is the run; completion by control message; 5 s exit delay | `{kind: job}`; process runs to completion | no event; template unchanged (it reads `RUN_ID`) |
| Handler entry points, `context`, `event` | `nuclio_sdk` types | same members, `dhserverless` types; no `nuclio_sdk` alias | imports in templates (`guardrail-handler.py` at run time, the others for type hints) |
| Async handlers | one in flight per process | up to `concurrency` in flight | – |
| Streaming responses | not exposed | generator (Python) or pass-through | – |
| Worker busy | 503 / `RESOURCE_EXHAUSTED` | same, plus `X-DH-Gateway-Error` | – |
| Health | `:8082/live`, `/ready`; `/__internal/health` on 8080; `uhttpc` | `:8082/live`, `/ready` (includes the workload probe); `dhgateway healthcheck` | probes must use `:8082` |
| Admin API `:8081` | yes | removed | – |
| `context.platform.call_function` | yes | not supported | – |
| Python logs | over socket, re-emitted by Go | direct stdout JSON | – |
| Python files in the layer | the wrapper, `run_handler.py`, `observable_executor.py` | the `dhserverless` package only; HTTP telemetry comes from the gateway | anything that imports `observable_executor` or `run_handler` from the layer |
| Python interpreter variable | `NUCLIO_PYTHON_EXE_PATH` | `DH_PYTHON` | if set by Core |
| Media interfaces (`rtsp`, `mjpeg`) | the reader waits for the function; one item at a time | latest-item buffer; `workers` items at a time, answers in order; an RTSP session is opened again (section 6.7.4) | – |
| WebSocket | one window for all clients; answers to the last client connected; as many clients as workers of the trigger | a window and answers for each client; `max_clients`, by default the calls the workload takes | optional `max_clients` |
| Sinks | `sink: {kind, attributes: {…}}` | attributes next to `kind`; the fixes of section 6.7.4 | builder |
| URL of a stream in events and logs | as configured | without its password | – |
| OpenAI-compatible servers | outside the processor | `openai` interface | optional adoption in model-serving runtimes |
| Non-Python workloads | the framework's own runtimes | worker protocol, pass-through, command | optional adoption |

## 9. Implementation plan

Phases 0–4 remove Nuclio with today's features. Phases 5–7 add the generalization. The
gateway is built as a new binary (`cmd/dhgateway`) and new images next to the existing
ones until phase 4.

Phase 5 depends only on phase 1. If LLM serving has priority over the media interfaces,
its `http` and `openai` parts can be done before phases 2 and 3.

### Phase 0: groundwork (about 1 week)

- [x] Agree the contract of section 4 with Core.
- [x] Freeze the config schema (6.9): `pkg/config/dh-gateway.schema.json`, with valid and
      invalid examples checked by `go test ./pkg/config/`.
- [x] Freeze the capability interfaces (6.4) and the pipeline (6.5): `pkg/core`,
      `pkg/pipeline`.
- [x] Freeze the worker protocol (6.6.1): `docs/spec/worker-protocol.md` and its test
      vectors.
- [x] Behaviour tests recorded from today's processor for the Python handler API: JSON
      auto-decode, return values, exceptions, job outcomes, 503 on a full pool
      (`test/behaviour`, on the shared `test/harness`). Not yet run with Core's own
      handler templates, which need the DigitalHub SDK and a Core instance.
- [x] Benchmark baseline (section 10): `test/bench`, results in `test/bench/results/`.
      Function scenarios against today's processor (HTTP, Open Inference over REST and
      gRPC, MJPEG, RTSP audio and video, job, idle memory, binary and image size) and pass-through
      references against a direct connection (HTTP, OpenAI streams, ext_proc). Not
      covered: TVM, image pull time.

### Phase 1: core, pipeline, Python workload, `job`, `http` (about 3 weeks)

- [x] `pkg/config` with schema and `validate`; `pkg/core`; `pkg/pipeline` (admission,
      deadlines, cancellation, `TryInvoke`, error attribution) with tests.
- [x] `pkg/obs`: slog, health server with readiness gates (`/startup`, `/ready`,
      `/live`), `healthcheck` subcommand, OTel setup (OTLP over HTTP or gRPC from the
      `OTEL_*` variables, opt-in Prometheus endpoint). Traces and metrics are checked
      end to end against a stand-in collector over OTLP/HTTP; OTLP/gRPC is wired the
      same way and has not been exercised.
- [x] `pkg/supervisor`: prepare step, managed children, signals, restart with backoff,
      exit codes, reaping of orphans. The reaping is tested on Linux, in a container,
      with children that exit at once while orphans come and go.
- [x] `pkg/workload/worker`: codec, managed pool, readiness gates, cancel, drain, stop.
- [x] `py/dhserverless`: `worker` (sync and async), `job`, types, conversion, logger,
      trace context, `context.worker_id`. `pytest` suite; codec round trip against the Go
      codec. `concurrency` is implemented for both kinds of handler.
- [x] `pkg/iface/job` with `python` and `command` workloads; `pkg/iface/http` (event
      path).
- [x] `cmd/dhgateway`, with end-to-end tests of the executable.
- [x] `Dockerfile.layer`: built for linux/arm64 (252 MB, 222 MB compressed;
      today's layer is 303 MB and 237 MB). Its `/opt/dh` tree was run inside a plain
      `python:3.12-slim` image as user 8877, with the configuration at the default path.
- [x] `Dockerfile.handler` (the full image): built for linux/arm64 (1 567 MB,
      658 MB compressed; today's is 2 264 MB and 883 MB). A function was run in it as a
      service and as a job, as user 8877, and the container reports healthy. Most of the
      difference is the package cache of the installer, which today's image keeps in a
      layer and this one removes in the step that creates it.
- [x] Behaviour tests pass against the gateway (`go test ./test/behaviour -target=gateway`).
- [ ] Core `python+job` and `python+serve` pass on a dev cluster with a Core branch that
      emits the new config.

Measured on the reference laptop, same scenarios as the baseline of phase 0
([test/bench](../../test/bench/README.md)):

| Scenario | Today's processor | Gateway |
|---|---|---|
| HTTP echo 1 KB, 2 workers | 17 303 req/s, 0.165 CPU ms/req | 26 209 req/s, 0.143 CPU ms/req |
| HTTP echo 1 MB, 2 workers | 179 req/s, 13.7 CPU ms/req | 534 req/s, 6.1 CPU ms/req |
| HTTP JSON 1 KB | 16 837 req/s | 25 056 req/s |
| Async handler awaiting 100 ms, one call at a time per process | 19.6 req/s | 19.8 req/s |
| The same with `concurrency` 32 | no such setting | 627 req/s, p50 102 ms |
| No-op job, start to exit | 16.2 s | 0.10 s |
| Idle, 2 workers × 500 MB | 1 096 MB | 1 064 MB |
| Stripped binary | 70.8 MB | 18.3 MB |
| Layer image, on disk / compressed | 303 MB / 237 MB | 252 MB / 222 MB |
| Full image, on disk / compressed | 2 264 MB / 883 MB | 1 567 MB / 658 MB |

### Phase 2: `openinference`, `tvm`, `extproc` (about 2 weeks)

- [x] Port `openinference` (REST, gRPC, validation, conversion) to the pipeline:
      `pkg/iface/openinference`, with the tests of the trigger. A function gets the
      request in the JSON form of the protocol, as today. Gateway errors carry
      `X-DH-Gateway-Error`, over gRPC as a trailer.
- [x] `TensorInvoker` fast path: gRPC and REST hand packed tensors to a workload that
      takes them, with no JSON form in between; raw gRPC contents are not copied.
- [x] Port `tvm` to `Workload`: `pkg/workload/tvm`, behind an `Engine` so that only the
      binding needs the `tvm` build tag and cgo. `workers` copies of the model run in
      one gateway, as `TVM_SERVE_WORKERS` did. Checked on linux/arm64 with the runtime
      libraries of TVM 0.26.0: compiled Relax models are served over REST and gRPC, one
      of them with an input and an output of each datatype a model can have
      (`TestTVMModelOverOpenInference`, `TestTVMModelOfEveryDatatype`, models of
      [compile_model.py](../../cmd/dhgateway/testdata/tvm/compile_model.py)), with the
      race detector on. CUDA is compiled by neither this check nor any other here.
- [x] Tensors: every datatype of the protocol on every way in and out, towards a
      function, a Python function with and without numpy, and a model (section 6.7.3).
- [x] Port `extproc`: `pkg/iface/extproc`. The exchange is the context of each call, so
      the per-worker arrays are gone; the server stops gracefully within the drain
      timeout. Header values reach a Python function as bytes, as they always have.
- [x] `test/extproc/envoy-compose`: Envoy 1.31 with the configuration of the scenario,
      the echo upstream and the gateway (`wrapprocessor`, Python function). Request and
      response bodies are rewritten, a function answers 403 in place of the upstream,
      240 requests pass without an error. The echo image of the compose file does not
      build any more (its Debian base has left the mirrors), so the upstream ran on the
      host.
- [x] The TVM image ([images/tvm](../../images/tvm)) builds the gateway with the `tvm`
      tag (`tvm cuda` for the CUDA image); the entrypoint writes the gateway
      configuration from the same `TVM_*` variables, or uses a mounted one. Built for
      linux/arm64 from a context staged as `build.sh` does (136 MB), and run: a compiled
      model is served over REST with the metadata of its `metadata.json`, and the
      container reports healthy. The release workflows test the new packages with the
      tag. Not run here: the workflows themselves, the CUDA Dockerfile, `build.sh` with
      its provenance checks, the amd64 and arm/v7 builds.
- [x] `Dockerfile.cgo` and `make test-gateway-cgo`: the gateway with the `tvm`
      and `openh264` tags is built and tested in one image, against the TVM runtime of
      the pinned release and models compiled for it, and the whole end-to-end suite runs
      against that executable. A workflow runs it on pull requests, for amd64 and arm64;
      it has not run on GitHub yet.
- [ ] Core `openinference+serve`, `guardrail+serve`, `tvm+serve` pass on a dev cluster.

Measured as in phase 1 ([results](../../test/bench/results/phase2-gateway-darwin-arm64.json)):

| Scenario | Today's processor | Gateway |
|---|---|---|
| Open Inference REST, FP32 1×3×224×224 as JSON, Python handler | 159 req/s, 57.7 CPU ms/req | 160 req/s, 57.1 CPU ms/req |
| Open Inference gRPC, the same tensor as raw bytes | 201 req/s, 15.8 CPU ms/req | 214 req/s, 16.0 CPU ms/req |
| Stripped binary, without TVM | 70.8 MB | 22.7 MB |

A Python handler gets the tensor as JSON on both paths, as today, and decoding 150 000
numbers in Python is what these two scenarios measure: the gateway does not change it.
The HTTP scenarios are where phase 1 left them. TVM has no scenario (section 10).

### Phase 3: `websocket`, `rtsp`, `mjpeg` and sinks (about 2 weeks)

- [x] Latest-item buffer and rolling window: `pkg/iface/media`. As many items with the
      workload as it takes calls, the newest one waiting, answers in order
      (section 6.7.4).
- [x] Port `mjpeg`: `pkg/iface/mjpeg`. Frames without a `Content-Length` are read too.
- [x] Port `rtsp`: `pkg/iface/rtsp`, audio and H.264 video in one package. A session
      that ends is opened again, which today's trigger does not do. The video test runs
      with the `openh264` tag against the synthetic video of the benchmarks and reads the
      index every frame carries.
- [x] Port `websocket`: `pkg/iface/websocket`. Each client has its own window, and its
      answers go to it.
- [x] Port the sinks: `pkg/sink`, without the registry. Not import changes only: running
      the scenarios showed what section 6.7.4 lists as fixed (the time of RTSP packets,
      the byte order of RTSP audio, pings of a WebSocket destination).
- [x] `test/mjpeg*`, `test/rtsp_*`, `test/websocket_*`: each has its converted
      `dh-gateway.yaml` and a script that runs it (`run.sh` since phase 4). Run on the
      reference laptop: the four
      `mjpeg` scenarios against the camera of their configuration (frames read back from
      the MJPEG sink, from the RTSP sink with ffmpeg, by the webhook and WebSocket test
      servers of the scenarios, the latter for 50 s without losing its connection);
      `websocket_discrete` with its client; the two `rtsp` configurations against the
      go2rtc server of the scenarios, audio from its MP3 and H.264 video from its MP4.
      Not run as they are: `websocket_stream` and the handlers of the two `rtsp`
      scenarios, which need Whisper and YOLO; the `rtsp` runs used a handler that reads
      the audio and decodes the frame.
- [x] Video in the images: no published image has the H.264 decoder, as today. When
      this phase was done a gateway without it refused `rtsp` with `media_type: video`
      at startup; since the video modes were added it accepts it, gives MJPEG and
      undecoded H.264, and reports an H.264 camera it cannot decode in its log
      (section 6.7.4). The full image takes the build
      argument `WITH_OPENH264=true`, which builds its gateway with cgo and the
      `openh264` tag and installs the library (section 6.11,
      [docs/openh264.md](../openh264.md)). Built that way for linux/arm64 and run as
      user 8877 against the go2rtc server of the scenarios: the frames of its H.264
      stream reach a Python function as JPEGs, and the container reports healthy.
- [ ] Core runs of the media runtimes on a dev cluster.

Measured as in phase 1 ([results](../../test/bench/results/phase3-gateway-darwin-arm64.json)),
with the processor measured in the same session
([results](../../test/bench/results/phase3-processor-darwin-arm64.json)):

| Scenario | Today's processor | Gateway |
|---|---|---|
| MJPEG 1280×720 at 30 frames/s, handler decodes and re-encodes each frame, 2 workers | 30.1 of 30 frames/s, 20.5 CPU ms per frame | 30.1 of 30 frames/s, 18.0 CPU ms per frame |
| RTSP audio, 16 kHz mono, the last 2 s every 200 ms | 5.0 of 5 windows/s, 6.4 CPU ms per window | 5.0 of 5 windows/s, 5.8 CPU ms per window |
| RTSP H.264 1280×720 at 30 frames/s, the latest frame every 100 ms | 10.1 of 10 frames/s, 30.2 CPU ms per frame, frame age 33 ms | 10.0 of 10 frames/s, 28.5 CPU ms per frame, frame age 33 ms |
| Stripped binary, without TVM and OpenH264 | 70.8 MB | 24.7 MB |

All three are bound by their source, and both targets process everything it offers: no
frame is dropped, by the gateway or by the source, which the scenarios ensure by never
giving the function more than it can do. The figure to compare is the CPU for each item. The audio scenario has 50 windows in its ten
seconds, which is at the resolution of the CPU measurement: runs of either target
have given between 2.6 and 6.4 ms. The benchmark does not overload the function, so
it does not show the difference a slow function makes; the end-to-end test
`TestASlowFunctionIsGivenTheLatestFrame` does. The other scenarios are where phases 1
and 2 left them.

### Phase 4: switch over and remove Nuclio (about 1 week here, plus the Core release)

- [x] Delete `cmd/processor`, `pkg/processor` and the Nuclio glue: 135 files, with the
      processor's integration tests (`integration_tests/`), its Python wrapper
      (`test/nuclio-wrapper/`) and the tests of the helper that was not carried over
      (`test/python/`). The last commit that has them is `c5132a0`.
- [x] Remove `nuclio/nuclio`, `nuclio-sdk-go`, `nuclio/errors`, `nuclio/logger`,
      `nuclio/zap` from `go.mod`: `go mod tidy` leaves 67 lines of 206. `go vet ./...` and
      `go test ./...` now cover the whole module.
- [x] Replace the Dockerfiles: `Dockerfile.layer` and `Dockerfile.handler` are the
      gateway's, under the names the release workflows and the version bump script use;
      `Dockerfile.cgo` is the build-and-test image. No `onbuild`, `uhttpc` or `nuclio.txt`;
      the requirements file of the SDK is written by the build. Both were built from the
      repository root for linux/arm64 (270 MB and 1.65 GB) and the full one run: a
      service and a job, as user 8877.
- [x] Update `README.md`, the Makefile, the workflows and the test configs. The README
      is the reference of the gateway. Every scenario of `test/` has its
      `dh-gateway.yaml` and `run.sh` only. The behaviour tests, the harness and the
      benchmark tool run the gateway only; the golden files of the behaviour tests keep
      what was recorded from the processor, with the two deliberate differences written
      into them. `test/openinference` is converted too: its pytest suite (141 tests over
      REST, gRPC and Triton's HTTP and gRPC clients) passes against the gateway, after
      one assertion on the wording of an error was updated.
- [ ] Release together with the Core version that emits the new contract (section 8),
      including the serve template guard `if int(context.worker_id) == 0` around
      `start_execution()`. Until then the images built from this tree do not run with a
      Core that writes the Nuclio configuration. The workflows are edited and have not
      run on GitHub.

### Phase 5: pass-through for `http`, `openai`, `openinference` (about 4 weeks)

- [x] `pkg/workload/server`: HTTP upstream (TCP and Unix socket), gRPC upstream, managed
      server processes, readiness checks (`httpGet`, `models`, `warmup`, and `tcp` and
      `grpc`), `restart`, `initTimeout`, `allowRemote`. `DH_UPSTREAM` runs the gateway
      in front of a server without a configuration file.
- [x] `http` interface stream path (reverse proxy, streaming, upgrades), in
      `pkg/iface/relay`, which the three interfaces share.
- [x] `openai` interface: operation table, body observers (JSON scanner, SSE, multipart
      field), GenAI spans and metrics, OpenAI-shaped gateway errors, cancellation.
- [x] `openinference` stream path: REST proxy, gRPC frame relay, partial field scan,
      `translate`, `validate`.
- [x] Sidecar topology (T2): external `server` workload over loopback and Unix socket;
      two-container test pod; behaviour when the workload container restarts
      ([test/sidecar](../../test/sidecar/README.md): the test runs two containers in one
      network namespace, and the pod manifest next to it has not been applied to a
      cluster).
- [x] Conformance suites and overhead benchmarks (section 10):
      [test/conformance](../../test/conformance/README.md) for HTTP through the three
      interfaces and for gRPC, [test/openai](../../test/openai/README.md) with the
      official Python client, and the pass-through scenarios of
      [test/bench](../../test/bench/README.md). The suites found three defects of the
      relay, which are fixed and pinned: request trailers were lost, a gRPC status
      without a message could arrive as a stream without a status, and an answer that
      began before its request had ended lost the rest of the request. The benchmarks
      say which parts of the budget of section 10 hold; see there.
- [ ] Validate in topology T1 with vLLM, the first Core engine runtime to adopt the
      `openai` interface (decision D7), one Open Inference model server and one custom
      container. SGLang, TEI and Ollama follow once vLLM is stable.
      Done with what runs on a laptop: llama.cpp's server with a small model, started
      by the gateway in the engine's own image
      ([test/openai/llamacpp](../../test/openai/README.md)), and MLServer, started by
      the gateway, over REST, gRPC and Triton's clients
      ([test/openinference/mlserver](../../test/openinference/mlserver/run.sh)); the
      custom container is the scripted engine of the sidecar test. **Open: vLLM**, which
      needs a GPU host, and the run under Core on a cluster.

The phase was reviewed on 2026-12-24 (the review document is in the history of the repository), and what
the review found is corrected: the stop and the restart of a managed server, what
`initTimeout` bounds, the reconnection over gRPC, upgrades that fail and upgraded
connections at a stop, `BYTES` tensors that are not text with `translate`, the pod
manifest of the sidecar, and the smaller defects of telemetry and validation. Sections
6.5, 6.6.3, 6.6.7, 6.7.1 and 6.8 say what the code does now, where the review found the
two apart. Its follow-up of the same day found defects in those corrections, which are
corrected too: a server that exits after `initTimeout` has passed is started again, the
wait for the first message of a gRPC call is under the `timeout`, the event path of
`openinference` is serialised as before, and an answer that `translate` cannot read is
`INTERNAL`.

What is left of the design of this phase, and not done: a route template for the `http`
interface. `gen_ai.provider.name` and content capture were added after the phase, as
sections 6.5 and 6.7.1 describe. The count of messages of `/realtime`, and the `extproc`
and `websocket` interfaces in front of a server, came with phase 6.

### Phase 6: external workers, remaining pass-through (about 1 week)

- [x] External worker-protocol connections (`unix://`, `tcp://`); worker conformance test.
      `kind: worker` as a whole: started by the gateway from `command`, or connected to
      at `address`, with reconnection (section 6.6.1). The reference worker listens with
      `--listen`. The specification has a section for external workers. `test/worker` is
      the conformance suite, with a second worker in Go.
- [x] `extproc` and `websocket` stream paths (section 6.6.3), and with the second the
      count of the messages of `/realtime` that phase 5 left.

Validated, besides the unit and end-to-end tests:

- the conformance suite against both workers, managed and listening, on macOS and Linux;
- a real Envoy (1.31) with an external processor reached directly and through the
  gateway: the client gets the same answers, bodies of 60 kB and eight requests at once
  included, and the messages are counted by phase (`test/extproc/passthrough`);
- a WebSocket server of the `websockets` package behind the gateway, with compression,
  pings in both directions, a message of 4 MiB, 500 messages sent at once and a close
  status of the server's own: the client sees the same directly and through the gateway,
  and the count of messages is exact (`test/websocket_passthrough`);
- a Python function as an external worker, with a gateway that restarts in front of it
  (end-to-end test);
- `http-echo-1k` after the changes to the worker: 25 900 requests/s, p50 0.29 ms, as in
  phases 1 to 3.

Not done:

- `rpc.server.duration` of section 6.10 is not recorded, on either path: the duration
  of a gRPC call is on its span and in `dh.gateway.upstream.duration`.
- An external worker was run next to the gateway as a process, not in two containers:
  the sidecar test of phase 5 has a server in that place, not a worker.
- No benchmark of the two new stream paths at this phase; phase 7 has them. The reader
  of WebSocket frames is on only for `websocket` and `openai`; the `http` interface
  relays upgrades without it.
- A worker of a third language. The suite and the sample worker are what such a worker
  is written against.

### Phase 7: efficiency and adoption (about 2 weeks)

- [x] `concurrency` for sync and async Python handlers; `preload`. `concurrency` came
      with phase 1 and is measured again below. `preload` is new: see the notes under
      this list.
- [x] Re-run all benchmarks against the baseline:
      [test/bench](../../test/bench/README.md), "The gateway after phase 7". Two
      scenarios were added for the stream paths of phase 6, which had none.
- [x] Proposal for Core: using the gateway in the `container` and model-serving runtimes,
      as a managed child (T1) or as a sidecar (T2): [core-adoption.md](core-adoption.md).

**`preload`, as implemented** (`pkg/workload/worker`, `py/dhserverless/worker.py`):

- **One process holds the function.** With `preload: true` the gateway starts one Python
  process, which listens on a Unix socket in a directory of the gateway's own, and
  connects to it once for each worker. The process loads the function at the first
  connection, so the gateway sees the stages, runs `init_context` once, freezes what the
  collector tracks (`gc.freeze()`), and forks a worker for each connection. A worker is
  the connection it was forked for: to the pool it is a worker like any other, on the
  worker protocol unchanged.
- **Why a socket and not inherited descriptors.** A worker that ends has to be replaced
  by a new fork, on a new connection. Passing a descriptor to a process that runs needs
  ancillary data on a Unix socket; connecting to a listener needs nothing, and is the
  code the external worker of phase 6 already uses. The conformance suite runs against
  the process as against any worker that listens.
- **Whose child a worker is.** The loading process's, not the gateway's. The gateway has
  the connection of a worker, and what the loading process tells it on a pipe it was
  started with: the process id of each worker it forked, and how each ended (the frames
  are in section 9 of the [worker protocol](../spec/worker-protocol.md)). The end of a
  worker is what the loading process says, not the end of its connection: a process
  that the worker started inherits the connection and holds it open, and the gateway
  would go on sending calls to a worker that is gone. The first form had only the
  connection, and did just that. With the report the gateway also has the exit status,
  for its log and, with `restart: never`, for its own exit code. A connection that ends
  with nothing said of its worker for the stop grace, 5 s, is a worker that is killed
  and taken for gone. Not sooner: a worker with an event loop closes its connection
  and then runs what the function registered to run at exit, and a wait of two
  seconds, as it first was, cut a slow flush of telemetry short.
- **Restart.** A worker that ends is forked again, at once the first time: the function
  is not loaded again. When the loading process itself ends, its workers are ended with
  it, since nothing could replace them, and the pool starts over with the usual backoff
  and the usual limit of five restarts in a row before the gateway is not live.
- **What a fork does not carry.** `init_context` must be a plain function: an `async`
  one is refused with a message that says why, since what it makes belongs to an event
  loop that the workers do not have. `after_fork(context)`, optional, runs in each
  worker before it is ready, on the loop that serves it when it is `async`: it is where
  threads, connections, an event loop's objects and a GPU context are made (weak point
  W17). Threads that `init_context` leaves running are reported in a warning.
  `context.worker_id` is `"0"` in `init_context` and the worker's own from `after_fork`
  on, so Core's template still starts a run once (decision D4).
- **How the loading process learns that a worker ended** is by asking, in its loop,
  and not in a handler of the signal that says so. The first form used a handler, which
  logged how the worker had ended: when the signal fell while the process was itself
  writing a log line, the handler waited for the logger's lock, which the interrupted
  code held, and the process stopped for good. The conformance suite found it on Linux,
  once in three runs, in the check that makes the process log. The signal now only
  writes a byte to a pipe, which ends the loop's wait for a connection: the gateway
  hears of the end of a worker at once. The loop asks once a second besides, and that
  is all it does when the function has its own arrangements for the signal. It asks
  after the workers it forked, by number: a process that `init_context` started is the
  function's to wait for.
- **What one worker cannot do to the others.** A forked worker does not run what was
  registered to run at exit before the fork: those handlers release what belongs to the
  loading process and is shared by all workers, a temporary directory for one. It runs
  what it registered itself. Three handlers are registered by their library once for
  a process and never again, so they are put back, each without what it held for the
  loading process: the flush of `logging`, the finalizers of `weakref`, which remove a
  `TemporaryDirectory`, and the end of the daemon processes of `multiprocessing`. The
  loading process runs its own when it is stopped. A fork that fails, for want of memory or of process ids, is
  the `fatal` of that one connection: the workers that run and the loaded function
  stay, and the gateway asks again with its usual backoff.
- **Stopping.** The loading process handles SIGTERM and SIGINT: it accepts nothing more,
  passes the stop to its workers, which finish what they have in flight, waits for
  them and exits with 0. As the main process of a container it would otherwise not be
  stopped by a signal at all. What a worker does with SIGTERM is undone in any process
  the function forks from it (`os.register_at_fork`), `multiprocessing` with the `fork`
  start method included: such a process would only note the signal and never end, and
  under an event loop the signal sent to it reached the worker, through the descriptor
  the loop has signals written to, and stopped the worker. A worker that listens
  (phase 6) had the same defect, and has the same correction.
- **Many open files.** The loading process waits with `selectors`, not `select()`,
  which refuses descriptors from 1024 up: the pipe it makes after `init_context` has
  such a number when the function keeps a thousand files open.
- **`after_fork` runs in every mode**, after `init_context`: without `preload` in the
  same process, and in a job too. A function that sets something up there does not
  depend on the setting. `preload` on a job does nothing, and is said in a warning.
- **Readiness** is as section 6.6.7 has it: the gate passes when every forked worker
  has said `ready`. A function that cannot be loaded ends the gateway with exit code 2,
  as without `preload`, however many workers there are: the workers asked for after the
  loading process has gone find nobody, and the start reports what the first worker was
  told, not that.
- **A directory to write to.** The socket is made in a directory under `TMPDIR`, or
  `/tmp`. A pod with a read-only root file system needs an `emptyDir` there; the
  gateway says so when it cannot make the directory.
- **What it saves.** Two workers that hold 500 MB each: 1 068 MB without, 554 MB with,
  on macOS. On Linux the resident sizes add up to more with `preload` (1 578 MB against
  1 065 MB), because each process is charged the pages it shares; counted once, as a
  container's memory is, it is 549 MB against 1 057 MB. The saving lasts as long as the
  workers only read what was loaded: a buffer, an array or a tensor stays shared, while
  small Python objects are copied little by little as their reference counts change.

**Benchmarks.** No function scenario moved from where its phase measured it. The
replacement holds what phase 1 set out to do: small requests at 25 400 requests/s against
17 300, a megabyte echoed with 5.7 ms of CPU against 13.7, a job that starts and ends in
0.10 s against 16.2 s, a binary of 25 MB against 71. The two stream paths of phase 6 are
measured for the first time: 0.34 ms added to an `ext_proc` exchange of four phases,
0.06 ms to a WebSocket message and its answer.

Against the acceptance of section 10:

| Acceptance | Result |
|---|---|
| `job` no-op at least 5 s shorter, under 1 s on the reference laptop | 0.10 s against 16.2 s |
| 1 MB `http` Python response: p50 and CPU lower than the processor | 13.1 ms and 5.7 ms of CPU, against 44.3 ms and 13.7 ms |
| `tvm` raw gRPC: CPU lower than the processor | not measured: there is no TVM scenario (the runtime needs its native libraries) |
| No regression on any functional test; the conformance suites show no difference | they pass, on macOS and on Linux, there in a container with and without an init process |

Not done in this phase:

- The opt-in `abandonTimeout` of weak point W18, which would recycle a process whose
  plain handler ignores a cancellation: it is not in the plan of this phase and is not
  implemented. A call that is given up keeps its place until the handler returns.
- `preload` was not run with a real model, nor on a GPU: the test function holds a
  buffer. What frameworks do across a fork is theirs to say.
- The proposal for Core is a proposal: nothing of it was run under Core, and vLLM was
  not run at all (section 7 of the proposal).
- The image sizes were not measured again.

### Phase 8: one description for each interface kind (about 1 week)

Today a new interface is written in its package and then named in several places of
`cmd/dhgateway/main.go` and in the schema, which have to agree. This phase gives each
kind one description, without changing what the gateway does.

What it removes:

| Today | Where |
|---|---|
| Two switches over the interface kinds, one that validates and one that starts | `supported()`, `startInterface()` |
| The support matrix of section 6.2 written three times | the schema, `supported()`, type assertions when an interface starts |
| Two ways to choose the stream path: by what the workload can do (`http`, `extproc`, `websocket`), and by its kind (`openinference`) | `startInterface()` |
| A workload that reads the kinds of the interfaces, to choose its readiness check | `serverOptions()` |
| Defaults that depend on an interface kind | `queueTimeout` of 60 s with `openinference`, in `runService()` |

Tasks:

- [x] **A table of interface descriptions**, one for each kind: its name, a function
      that validates its attributes, a function that starts it. The table is a list
      written out in one place. Kinds do not register themselves at program start: what
      a gateway is built with stays readable in one file, and there is no order of
      initialisation to depend on.
- [x] **What a workload can do, from its configuration**: events, HTTP upstream, gRPC
      upstream, typed tensors, run to completion. `dhgateway validate` starts nothing,
      and a `server` has an HTTP upstream only when `workload.http` is set, so this is
      computed from the configuration and not asked of a running workload. Validation
      and start both use it, and `openinference` chooses its path as the others do.
- [x] **A test that the schema and the table agree**, for every pair of workload kind
      and interface kind. The schema stays written by hand and normative: Core tests
      against it. It is checked against the code, not generated from it.
- [x] **Defaults of a protocol declared by its interface**: the readiness check a
      server is held to when the configuration names none (`openai`, `openinference`),
      and the default `queueTimeout`. `serverOptions()` and `runService()` stop reading
      interface kinds.
- [x] **One way for a workload to report its gates.** The three ways to start a
      workload stay three: their gates and their exit codes differ for reasons that
      section 6.6 gives. They are handed the same reporter in place of each wiring its
      own.

**As implemented** (`cmd/dhgateway`, which is now three files: `main.go` for the
commands and the life of a run, `interfaces.go`, `workloads.go`):

- **The table** is `interfaceKinds`, a list of eight descriptions. A description has
  the name of the kind; `serves`, which says from what a workload can do whether the
  kind can be put in front of it; `check`, for what the schema cannot say of the
  attributes; `start`; whether the kind reads a source in place of listening; the
  default `queueTimeout` it asks for; and the protocol whose readiness check a server
  behind it is held to. `main.go` and `workloads.go` no longer branch on the kind of
  an interface; `main.go` asks only whether the configuration is a job. To add a kind:
  its package, one entry in the table, its part of the schema, its name among the
  constants of `pkg/config`, and the least configuration of it in the test that holds
  the table and the schema together, which fails until it is there.
- **What is known of a kind outside the table** is one thing: `pkg/config` applies
  `DH_HTTP_PORT` to the interfaces of kind `http`. It does so to the configuration as
  read, before the schema is asked, so that the value is validated with the rest. The
  bound of a body that becomes an event, which `pkg/config` also held, is now the
  check of `http` in the table: it asks whether the workload takes events, not which
  kind it is. `config.Parse` alone no longer applies it; the gateway does, in
  `validate` and at the start, with the message and the path it had.
- **`job` has no `start`**, and its description says why: it is not started and
  stopped next to others, the gateway runs it and ends with it. `rtsp` and `mjpeg` are
  marked as reading a source. Sinks are chosen where they were, by the code the two
  share.
- **Abilities.** `abilitiesOf(workload)` is the one place that maps a kind of workload
  to what it can do: `python` takes events and can be run to completion; `worker`
  takes events; `command` runs to completion; `tvm` takes typed tensors; `server` is
  relayed to, on the HTTP and gRPC upstreams its configuration names. Being a server
  is an ability of its own beside the two upstreams, since the support matrix accepts
  `http` in front of any server and the check then says that `workload.http` is
  missing. Each interface is started on the path its description picks from the
  abilities; the upstream objects are taken from the started workload once, in one
  place, and handed to every interface that relays, `openinference` included. A
  workload that lacks what its configuration promises, an upstream or the taking of
  tensors, is reported there as a fault of the gateway: without that, a model that did
  not take tensors would be served through events and nothing would say so.
- **The schema and the table** are held together by
  `TestTheSchemaAndTheTableAgreeOnEveryPair`: for each of the 40 pairs, the least
  configuration the schema could take is validated, and the answer compared with
  `serves`. Another test checks that both name the same kinds. Making `openai` serve a
  function in the table fails the first.
- **Defaults.** A kind may ask for a `queueTimeout` longer or shorter than the 10 s
  of the gateway. The workload has one queue for all its interfaces, so
  `queueTimeoutOf` is the longest of their waits, each being what its kind asks for
  and 10 s for a kind that asks for nothing: a kind that asks for 5 s gets them when
  no other interface asks for more. `readinessOf` is the protocol of the first kind,
  in the order of the table, that names one and is in the configuration.
  `openinference` comes before `openai` there, which keeps what the code did.
- **The reporter** has four things a workload can say: the state of a gate, whether it
  has been started, that it exited and is not started again, and that it does not come
  back. All three ways of starting use it.

What changed in behaviour, and it is small:

- A gate of the workload is no longer set once the gateway is stopping, whatever way
  the workload was started. A server already did this for all its gates and the
  workers for all but one; a model loaded into the gateway did not. The gates the
  gateway sets itself are not concerned: a SIGTERM while a model loads does not end
  the load, and `interfaces.listening` still passes after it, with the gate of the
  model left at "loading the model". The gateway drains at once then.
- A configuration with two mistakes may have the other one reported first. The bound
  of an event's body is checked with the interfaces, after the workload and after the
  names of the interfaces, where it used to come before them. Which configurations
  are valid has not changed.

How it was checked, beyond the suites: a gateway built from the commit before and one
built after were asked to `validate` 573 configurations, each workload against each
interface with varied attributes and the files of the repository. They gave the same
exit code and the same text for all but one, where the schema library lists three
unknown properties in an order that changes from run to run of the same binary. After
the review of the phase the same was done with 693: the exit codes are the same for
all, and the text for 667. The other 26 have two mistakes each, one of them the bound
of a body, and now report the other.

Not done: the two switches over the kinds of workload that remain, in `checkWorkload`
and in what starts a service, are not a table. There are three ways to start five kinds,
and the plan keeps them.

Not part of it:

- Kinds that register themselves, or are added from outside this repository. There are
  eight interface kinds and five workload kinds, in one repository, and few new ones in
  sight. This is to be looked at again if kinds are written elsewhere, or if several
  become optional at build time as `tvm` is.
- A single shape for every kind. `job` is a lifecycle without a listener, `rtsp` and
  `mjpeg` read a source, a sink is a third thing: a description may say so, and is not
  bent to hide it.
- Any change of behaviour, of the configuration or of the schema.

How it is checked: the end-to-end, conformance, worker conformance and behaviour suites
pass unchanged, and so do the valid and invalid configurations of `pkg/config/testdata`,
with the same messages.

Rough total: about 9 weeks for phases 0–4, 7 more for phases 5–7 and 1 for phase 8, for
one engineer, not counting the Core changes. These are estimates, not measurements.

## 10. Validation

**Functional**

- Behaviour tests from phase 0.
- All existing Go unit tests, adapted to the new interfaces.
- **Binding contract suite:** one set of tests run against every binding with a reference
  echo workload (success, error, timeout, cancellation, large body, streaming, restart).
- **Job suite:** success, handler exception, failed init, non-2xx return, SIGTERM during
  the run (`finally` blocks executed), timeout, a child that ignores SIGTERM, each with
  its exit code.
- **Transparency conformance suite:** for each pass-through protocol, the same client runs
  against the workload directly and through the gateway; responses, headers, trailers,
  status codes and stream timing must match. Cases: chunked and SSE responses, large
  uploads, `100-continue`, upgrades, client cancellation, gRPC deadlines, metadata,
  trailers, compression, max message size, health and reflection services.
- **OpenAI conformance:** the official Python client against a scripted mock server and
  against one real OpenAI-compatible server, directly and through the gateway: chat and
  completions (streamed and not), responses, embeddings, audio upload, speech download,
  realtime over WebSocket, an unknown path, upstream error bodies, client abort in the
  middle of a stream (the upstream request must be cancelled). Telemetry assertions:
  model, usage, finish reason, time to first token.
- Core end-to-end on a dev cluster: `python+job`, `python+serve` (full image and layer on
  a custom base image), `openinference+serve`, `guardrail+serve`, `hydra` job and subtask,
  `tvm+serve`.

**Performance**

| Scenario | Compared with | Measure |
|---|---|---|
| `http` + Python echo, 1 KB and 1 MB, 2 workers | today's processor | p50/p99, requests/s, CPU per request |
| `http` + async Python handler, 100 ms simulated I/O, `concurrency` 32 | today's processor | requests/s per process |
| `openinference` + Python, FP32 1×3×224×224, REST and gRPC | today's processor | p50/p99, requests/s |
| `openinference` + `tvm`, raw gRPC and REST | today's processor | p50/p99, CPU per request |
| `openinference` + Rust TVM runtime, pass-through | direct, and in-process `tvm` | added p50/p99, CPU |
| `http` pass-through, 1 KB, 1 MB, token stream | direct | added p50/p99, CPU, time to first byte |
| `openai` chat stream, mock server at a fixed token rate, 1 and 200 concurrent streams | direct | added time to first token, added delay per chunk, CPU |
| `openai` chat with a 5 MB inline image | direct | added latency and CPU of body observation, on and off |
| `extproc` pass-through | direct | added p50/p99 per phase |
| `mjpeg` 30 fps 720p, JPEG re-encode handler | today's processor | processed fps, dropped frames, CPU |
| `job` no-op | today's processor | wall time from container start to exit |
| idle service, 2 workers, 500 MB model | today's processor | RSS, with and without `preload` |
| image | today's processor | layer size, binary size, pull time |

The runner and the baselines recorded on the reference laptop are in
[test/bench](../../test/bench/README.md). Two figures from them set the expectations:
small HTTP requests are already cheap today (0.16 ms of CPU per 1 KB request), while
payload-heavy paths are not (13 ms of CPU per 1 MB echo; 59 ms per image-sized tensor over
REST and 16 ms over gRPC, with a handler that does no inference).

**Acceptance**

- No regression on any functional test; the conformance suites show no difference.
- `job` no-op wall time at least 5 s shorter (the baseline on the reference laptop is
  16.1 s; the target for the gateway is under 1 s there).
- 1 MB `http` Python response: p50 latency and CPU per request lower than today's processor.
- `tvm` raw gRPC: CPU per request lower than today's processor.
- Pass-through budget, to be confirmed with the first measurements: added p50 latency at
  most 0.3 ms for 1 KB HTTP and unary gRPC on loopback; throughput at most 5% below
  direct; no added delay to the first byte or first token of a stream beyond the same
  0.3 ms; gateway RSS independent of payload size on the stream path.
- Gateway binary at most half the current stripped size.

**Measured in phase 5** ([test/bench](../../test/bench/README.md), on the reference
laptop, with client, gateway and server on one machine):

- Added p50 latency for 1 KB HTTP: 0.11 ms. Within the budget.
- Time between the events of a stream: unchanged, at one stream and at 200. The first
  event comes 0.56 ms later at the median when streams are opened one at a time, which
  is over the budget of 0.3 ms, and shows no delay under 200 concurrent streams.
- Throughput: 4% below direct with a 5 MB prompt, where the server does some work. Half
  of direct against a server that does none, since a hop that takes as long as the
  server halves a closed loop. The budget of 5% is therefore kept as a budget for
  servers whose own time is at least a few milliseconds, which model servers are, and
  the cost of the gateway is stated for the others: 0.13 ms of CPU for a small request.
- Memory of the gateway: between 22 and 28 MiB while relaying uploads of 512 MiB.
  Independent of the size of the payload.
- Reading the bodies of a 5 MB prompt: 0.14 ms of CPU, 8% of what the gateway spends on
  the request.
- Unary gRPC of 1 KB was not measured on its own. With a 0.6 MB tensor the relay adds
  0.64 ms at the median.
- The binary is 25.1 MB, against 70.8 MB.

## 11. Decisions

The open questions of the draft were resolved as follows.

| # | Question | Decision |
|---|---|---|
| D1 | Names | Binary `dhgateway`; layer mounted at `/opt/dh` by default; config file `dh-gateway.yaml` (fallback location `/etc/dh/dh-gateway.yaml`); Python package `dhserverless`. |
| D2 | `nuclio_sdk` imports in user code | No alias. Clean break: templates and tests are switched to `dhserverless`; users change the import or add `nuclio-sdk` to their requirements. |
| D3 | Default `concurrency` | 1 for every handler, sync or async. Higher values are an explicit setting per function. |
| D4 | `start_execution()` with several workers | Core's serve template calls it on worker 0 only (`int(context.worker_id) == 0`; the id is a string). Delivered with the Core alignment of phase 4. |
| D5 | Events to a plain HTTP server | Excluded. `server` workloads are pass-through only; a combination that would need events is a configuration error. CloudEvents if it is needed later. |
| D6 | Token usage for `openai` streams when the client does not ask for it | Deferred. No request or response rewriting now; revisit once real usage shows how often token counts are missing. |
| D7 | First Core engine runtime behind `openai` | vLLM. SGLang, TEI and Ollama follow once it is stable. KubeAI stays outside. |
| D8 | TVM default | In-process `tvm` stays the default on every target for now. The phase 5 benchmark decides, per target, whether the Rust runtime behind pass-through replaces it. |
| D9 | Sidecar topology (T2) | Supported, next to the managed-child topology (T1). Services with an external workload only; Python functions and jobs stay in T1. |
| D10 | Prometheus scrape endpoint | Opt-in `GET /metrics` on the health port; OTLP is the default. |
| D11 | Readiness warm-up for OpenAI engines | Per engine: on by default for engines that load lazily (Ollama), off for vLLM, SGLang and TEI. Overridable per run. |
| D12 | Requirements installation at start | The gateway is the container command and runs Core's launcher script as the workload's prepare step, visible as a readiness gate. No packaging logic in the gateway. |
| D13 | Worker count Core emits for Python services | `workers: 1`. It is what runs today, since `maxWorkers: 2` is ignored by the standalone processor. More workers are a deliberate setting per function. |

## 12. Open questions

None at this stage. Two decisions are explicitly provisional and come back with data:
D6 (token usage for streams) after real usage, D8 (TVM default) after the phase 5
benchmark. Figures marked as estimates or budgets in sections 9 and 10 are confirmed by
the first measurements.
