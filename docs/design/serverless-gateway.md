<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Design: serverless gateway

| | |
|---|---|
| Scope | `digitalhub-serverless`: the gateway, the Python worker, the images |
| Normative with this document | the [configuration schema](../../pkg/config/dh-gateway.schema.json) and the [worker protocol](../spec/worker-protocol.md) |
| User reference | [README](../../README.md) |
| Plan, status and history | [serverless-gateway-plan.md](serverless-gateway-plan.md) |

## 1. Summary

The serverless gateway, `dhgateway`, is a small Go program that sits in front of an
executable **workload** and serves it to the network, to a media source or to a job run:

- The gateway implements a set of **interfaces**: `job`, `http`, `openai`,
  `openinference`, `extproc`, `websocket`, `rtsp`, `mjpeg` (the last three with sinks).
- The workload is whatever runs the user logic. It is reached in one of these ways:
  1. the **worker protocol**: a process driven over a socket, which the gateway starts or
     connects to. A Python function is a workload of this kind, served by a lightweight
     Python worker shipped with the gateway;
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

The scope is deliberately small: one workload, in the same pod, and no platform features.

Section 4 is the contract with DigitalHub Core and with user functions, section 6 the
design and its specification. Section 7 reviews the design: its strong points, its weak
points and how each weak point is mitigated. Section 9 lists the decisions.

## 2. Goals and non-goals

**Goals**

1. Serve a plain Python function through any of the interfaces, with a handler API of two
   entry points: `init_context(context)` and `handler(context, event)` (section 4.3).
2. Let a workload that already implements an interface's protocol run behind the gateway
   unchanged, gaining only the common functions. This includes OpenAI-compatible servers.
3. Implement the common functions once, in Go, for every workload kind.
4. Be efficient for Python functions, jobs and TVM, and add a bounded, measured overhead
   for pass-through (section 8).
5. Be operable standalone: health, OTLP telemetry, structured logs, signals.
6. Give Core a small contract: one configuration file with a published schema, a
   relocatable layer, a Python worker with no dependencies to install.
7. Depend on no serverless framework, and carry no names of one in configuration, paths,
   environment variables or code.

**Non-goals**

- Compatibility with the configuration, layout, flags or wrapper protocol of Nuclio.
- A service mesh or API gateway. No routing between services, load balancing, retries,
  TLS termination, authentication, rate limiting per client. The gateway has exactly one
  workload, next to it in the same pod.
- An LLM gateway. No API-key validation, model routing or aliasing, token quotas, prompt
  caching or request rewriting on the `openai` interface.
- An OpenAI API implementation on behalf of a function. `openai` is pass-through only; a
  Python function that wants to expose such an API uses the `http` interface.
- Runtimes for other languages. Other languages are served through the worker protocol,
  or pass-through; the gateway ships a worker only for Python.
- Event sources that Core does not emit (cron, Kafka, Kinesis, PubSub, EventHub, v3io,
  MQTT, NATS, RabbitMQ), an admin API, `context.platform.call_function`, platform metric
  sinks.

## 3. Design drivers

What the design answers to. Each driver is a property the gateway must have, with the
choice that gives it.

| Driver | Choice | Section |
|---|---|---|
| A model is loaded as few times as possible: each Python process that runs `init_context` holds its own copy | one pool of workers for all interfaces, several calls per process (`concurrency`), and workers forked from one process that loaded the function (`preload`) | 6.6.1 |
| Payloads are large (images, tensors, audio) | bodies travel as raw bytes, never encoded; tensors reach TVM without a JSON form | 6.6.1, 6.6.4 |
| A job is a process, not a message | run to completion: start, wait, exit with its code | 6.6.5 |
| The gateway is mounted into images of any base | a static binary and a worker of standard-library Python, in a relocatable layer | 4.1 |
| A workload that already speaks a protocol must not be turned into an event handler | pass-through relays, which do not decode what they carry | 6.6.3 |
| What a call costs must be visible without code in the function | telemetry in the gateway, which also sees the time spent waiting for a worker | 6.5, 6.10 |
| Loading takes minutes, and must not look like a failure nor receive traffic | named readiness gates, and ports that open after them | 6.6.7 |
| A live source does not wait for a function | a buffer of the latest item, and no queue behind it | 6.7.4 |

## 4. Contract with DigitalHub Core

### 4.1 Layer, binary and command line

The layer image is `FROM scratch` and is mounted as an image volume. It is
**relocatable**: the gateway finds the other files relative to its own executable, so the
mount path is Core's choice. `/opt/dh` is used in this document.

There are two layer images. The default one, `digitalhub-serverless`, is for the runtimes
that do not need the DigitalHub SDK. It is the same for every Python version, and its tag
is the release. `digitalhub-serverless-sdk` adds the wheels of the SDK and runtimes, which
are built for one Python version: its tag is `<python>-<release>`, and Core mounts the one
of the Python of the function's image.

| Path under the layer root | Content | Layer |
|---|---|---|
| `bin/dhgateway` | the gateway (static binary) | both |
| `bin/uv`, `bin/uvx` | the installer that Core's launcher script uses | both |
| `python/dhserverless/` | the Python worker, as source, standard library only | both |
| `whl/` | wheels for the DigitalHub SDK and runtimes | with the SDK |
| `requirements/common.txt` | DigitalHub SDK and runtime requirements | with the SDK |

There is no requirements file for the worker: it has nothing to install. The gateway adds
`<root>/python` to `PYTHONPATH` of the Python processes it starts.

| Command | Use |
|---|---|
| `dhgateway run [--config <file>]` | run. The file is given by the flag, else by `DH_CONFIG`, else it is `/etc/dh/dh-gateway.yaml` |
| `dhgateway validate [--config <file>]` | check a configuration, found in the same way, against the schema and the support matrix; exit 0 or 125 |
| `dhgateway healthcheck [--address <addr>] [--path <path>]` | ask the local health endpoint, `/ready` unless `--path` says otherwise; exit 0 or 1 (Docker `HEALTHCHECK`). The address is the flag, else `DH_HEALTH_ADDR`, else `:8082`: the configuration file is not read |
| `dhgateway version` | version, build tags (for example `tvm`) |

The gateway is the container command. Core's launcher script does not wrap it: the script
creates the virtual environment and installs the requirements, and the gateway runs it as
the workload's **prepare** step, before the workload starts (decision D12, section
6.6.6). The health endpoint is therefore up while packages install.

### 4.2 Configuration file

One YAML file, with a JSON schema published with each release. Full reference in
section 6.9. The common cases:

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
  command: ["vllm", "serve", "/models/my-model", "--host", "127.0.0.1", "--port", "8000"]
  http: http://127.0.0.1:8000
interfaces:
  - {kind: openai, port: 8080}
```

The attributes of an interface (`openinference`, `extproc`, `websocket`, `rtsp`, `mjpeg`)
and of a sink are documented in the [README](../../README.md). They sit next to `kind`:
there is no `attributes:` wrapper.

### 4.3 Python handler API

- `PYTHONPATH` includes the home directory; `handler.py` and `main.py` live there.
- `init_context(context)` is optional and runs once per Python process, or once for all
  workers with `preload` (section 6.6.1).
- `after_fork(context)` is optional and runs once in each worker, after `init_context` and
  before the first event. It runs in every mode, jobs included.
- `handler(context, event)` can be `def` or `async def`.
- Environment: `PROJECT_NAME`, `RUN_ID`, Core credentials, user envs and secrets.

| Object | Members |
|---|---|
| `context` | `logger.{debug,info,warn,error}` and their `*_with(msg, **kw)` forms, with `warning` as an alias of `warn`; `Response`; `user_data`; `worker_id` (a string, `"0"` for the first worker); `trigger`, `trigger_name`; attributes set by `init_context`. `platform.call_function` raises `NotImplementedError` |
| `event` | `id`, `trigger.{kind,name}`, `method`, `path`, `url`, `headers` (canonical names; their values are `bytes` with `extproc`), `fields` (a dictionary), `content_type`, `body`, `size`, `timestamp`, `get_header()` |
| `event.body` | `bytes`; `None` for a request without a body. Decoded with `json.loads` when `content_type` is exactly `application/json` and the body parses: any JSON value, a string included. A charset parameter, an invalid body or an empty body leave it as `bytes`. |
| return value | `str` → 200 `text/plain`; `dict` or `list` → 200 `application/json`; `(status, body)` with a `str` or `bytes` body as `text/plain` and any other body as JSON; `Response(body, headers, content_type, status_code)`, default content type `text/plain`, a `dict` or `list` body encoded as JSON; `bytes` → 200 `text/plain`; a generator, plain or `async`, → a streamed response; any other value → its `str()`; exception → 500 `text/plain` with the message and the traceback |
| no free worker | 503 with an empty body |

These rules are held by recorded cases in
[test/behaviour](../../test/behaviour/README.md), against which the gateway is tested.

The types are owned by `dhserverless`. The gateway neither needs nor installs
`nuclio_sdk`, and ships no alias for it (decision D2). A function that imports it changes
the import to `dhserverless`, or adds `nuclio-sdk` to its own requirements. The second
works because a returned object is accepted by shape (`status_code`, `body`), not by
class.

### 4.4 Ports, health and exit codes

| Port | Use |
|---|---|
| 8080 | default for `http`, `openai`, OpenInference REST |
| 9000 | default for OpenInference gRPC |
| as configured | `extproc`, `websocket`, listening sinks |
| 8082 | health: `GET /startup`, `GET /ready`, `GET /live` (section 6.6.7) |

In front of a server, the health port is the only endpoint the gateway answers itself.
Where the gateway implements the protocol for a function or a TVM model, it also answers
the parts that are not inference: server and model health and metadata on `openinference`,
gRPC health and reflection on `extproc`.

Services: SIGTERM or SIGINT stops accepting work, waits for what is in flight up to
`drainTimeout` (20 s by default) and exits (section 6.8). The grace period of the pod has
to be longer than that.

Jobs: the exit code of the gateway is the result of the run.

| Exit code | Meaning |
|---|---|
| 0 | the workload ended successfully, or the service was stopped |
| 1 | a Python job whose handler raised, or returned a status outside 2xx. A service that could not start for a reason of its own, such as a port that is taken, or whose workload exited with 0 and is not restarted |
| 2 | the function could not be loaded: import or `init_context` failed, a managed worker said `fatal`, or `initTimeout` passed for either. Also a TVM model that could not be loaded |
| 124 | `timeout` of the job interface exceeded |
| 125 | invalid gateway configuration, or an error in the command line |
| 126 | the prepare step failed, the workload could not be started, or a server or an external worker was not ready within `initTimeout` |
| 128 + n | the workload was killed by signal n. A Python job that ends on SIGTERM, and a stop during the prepare step, give 143 |
| other | the code of a `command` workload, unchanged, or of a managed server that exited and is not restarted |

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
| **Interface** | A protocol the gateway exposes or consumes on behalf of the workload. |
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
     ┌───────────────────┬────────────────────────────┬──────────────┴─┬──────────────┐
     ▼                   ▼                            ▼                ▼              ▼
 worker protocol    worker protocol              pass-through     run to          in-process
 managed pool       external process             (HTTP, OpenAI,   completion      (tvm, cgo)
 (Python function)  (unix/tcp socket)            v2, ext_proc,    (Python job,
                                                 WebSocket)       any command)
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
| `openinference` | v2 JSON event | REST proxy; gRPC frame relay; gRPC→REST translation | – | typed tensors |
| `extproc` | phase events | gRPC stream relay | – | – |
| `websocket` | message events | HTTP relay with upgrade | – | – |
| `rtsp`, `mjpeg` | frame / chunk events | – | – | – |

- `rtsp` and `mjpeg` are source adapters, not proxies: the gateway is the client of the
  media source and turns the stream into events. There is no protocol to pass through,
  so they need a `python` or `worker` workload.
- A `server` workload never receives events (decision D5). An interface that could only
  reach it by building events is a configuration error, reported at startup.
- `job` is a lifecycle, not a protocol: no listener, no event, no pool. It cannot be
  combined with other interfaces.
- Only combinations with a named use case are supported. The others fail at startup, and in
  `dhgateway validate`, with exit code 125 and an error that names the interface and the
  workload kind.

### 6.3 Package layout

```
cmd/dhgateway/                 subcommands and the life of a run (main.go), the table of
                               interface kinds (interfaces.go), workloads (workloads.go)
pkg/config/                    config file reader, schema, validation
pkg/core/                      Event, Response, Workload + capability interfaces, errors
pkg/pipeline/                  admission, deadlines, telemetry, access log, content capture
pkg/workload/worker/           worker protocol: codec, managed pool, preload, external link
pkg/workload/server/           HTTP and gRPC upstreams for pass-through, readiness checks
pkg/workload/command/          run to completion
pkg/workload/tvm/              TVM runtime (build tag, cgo)
pkg/supervisor/                prepare step, child processes, signals, reaping
pkg/iface/{job,http,openai,openinference,extproc,websocket,rtsp,mjpeg}/
pkg/iface/relay/               the HTTP and gRPC relays of the pass-through interfaces
pkg/iface/media/               latest-item buffer and rolling window of rtsp, mjpeg, websocket
pkg/sink/{rtsp,mjpeg,websocket,webhook}/          where the answers of a media interface go
pkg/obs/                       health server and gates, OTel setup, logging
pkg/proto/inference/v2/        the Open Inference protocol
py/dhserverless/               Python worker (reference worker-protocol implementation)
```

### 6.4 Core types and capability interfaces

Every workload implements `Workload`. A workload can also implement optional capabilities.
An interface asks for the capability it needs and, where it has an event path, falls back
to `Invoke`.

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
    Body        []byte              // must not change once the event was handed over
    Timestamp   time.Time
}

type Response struct {
    StatusCode  int
    ContentType string
    Headers     map[string]string
    Body        []byte
    Stream      <-chan []byte   // non-nil for streamed responses
    StreamErr   func() error    // after Stream is closed: whether it ended early
    StreamCut   <-chan struct{} // closed when the workload itself cuts the stream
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

// TensorMetadataProvider: the tensors a model declares. Used by openinference.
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

    ErrUnsupported = errors.New("gateway: workload does not accept events") // Invoke of a workload without an event path
)
```

The bytes of `Event.Body` must not change, nor be reused, after the event was handed to a
workload, also once `Invoke` has returned: a call that ends early leaves the rest of its
frame to be written after it (section 6.6.1).

**The table of interface kinds.** Every kind the gateway is built with is described in one
list, `interfaceKinds` in `cmd/dhgateway/interfaces.go`. Kinds do not register themselves:
what a gateway contains is readable in one file, and there is no order of initialisation
to depend on. A description has:

- the name of the kind, and whether it reads a source in place of listening;
- `serves`: from what a workload can do, whether the kind can be put in front of it;
- `check`: what the schema cannot say of the attributes;
- `start`, which `job` does not have: the gateway runs a job and ends with it;
- the defaults of its protocol: the `queueTimeout` it asks for, and the readiness check a
  server behind it is held to when the configuration names none. With several interfaces,
  `queueTimeout` is the longest of their waits, and the readiness check that of the first
  kind in the table that names one.

What a workload can do is computed from its **configuration**, not asked of a running
workload, so `dhgateway validate` and the start use the same answer: `python` takes events
and can be run to completion, `worker` takes events, `command` runs to completion, `tvm`
takes typed tensors, `server` is relayed to on the upstreams its configuration names. The
schema states the support matrix too; it is written by hand and normative, and a test
holds it and the table together for every pair of kinds.

The packages of the interfaces and of the workloads do not name each other's kinds, and
meet through the types above. All ways of starting a workload report its state through one
reporter: the state of a gate, that it was started, that it exited and is not started
again, that it does not come back.

### 6.5 Pipeline: the common functions

The pipeline is the only place that implements the common functions. Both paths go through
it, so a pass-through call and a Python call are limited, timed, traced and logged by the
same code.

```go
type Call struct {
    Interface, Name string            // "openinference", interface name
    Operation       string            // method or RPC name, low cardinality
    Attributes      []attribute.KeyValue
    StatusAttribute string            // span attribute that receives the status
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

**Capacity for media.** Media interfaces put a one-slot "latest frame" buffer in front of
`TryInvoke`: a frame that arrives while the workload is busy replaces the pending one
(`dh.events.dropped`). Section 6.7.4 has the details.

`TryInvoke` asks for capacity before anything is recorded of the call. A media interface
asks at the rate of its source, and "not now" is the state of the workload, not a failure
of the gateway: it leaves no span, is not counted in `dh.gateway.rejected` and is not in
the access log. When the gateway has room and the workload itself has none, the call has
a span, which ends without an error status and with `dh.gateway.declined`. What a busy
workload costs is counted where it is known, in `dh.events.dropped`.

**Content capture** (`pkg/pipeline/content.go`):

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

Jobs do not use the pipeline (section 6.6.5).

### 6.6 Workloads

#### 6.6.1 Worker protocol (`python`, `worker`)

The worker protocol is how the gateway drives a process that does not serve a network
protocol of its own. It is documented and versioned so any executable can implement it;
`dhserverless` (Python) is the reference implementation and the only one shipped. The
normative text is [docs/spec/worker-protocol.md](../spec/worker-protocol.md), with test
vectors; what follows is a summary.

**Connection**

| Mode | How |
|---|---|
| managed | The gateway starts `command` with a `socketpair` end inherited as fd 3, `workers` times. No socket files, no ports. |
| external | The gateway dials `address` (`unix://…` or `tcp://…`). One connection; requests are multiplexed by id. |

A Python function is the managed mode with a generated command:

```
python3 -u -m dhserverless.worker --handler handler:handler --fd 3 --worker-id <i>
```

`python3` is taken from `DH_PYTHON`, else from `PATH`, in the environment left by the
prepare step (so the virtual environment it created is used). stdout and stderr are
inherited, so worker logs go straight to the container log.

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
| `hello` | `v` (protocol version), `worker_id`, `max_frame`, optionally `link` | – | first frame |
| `event` | `id`, `kind`, `name`, `method`, `path`, `url`, `headers`, `fields`, `content_type`, `ts`, `has_body`, and `traceparent` when tracing is on | event body | event |
| `cancel` | `id` | – | best effort |
| `drain` | | – | stop taking new events |
| `stop` | `deadline_ms` | – | terminate |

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

**The pool**

- There is one pool for the whole gateway, shared by all interfaces and by both modes.
  What is at the other end of a link is a process the gateway started or a connection to a
  worker it did not: calls, cancellation and frame limits are the same code.
- How many calls a worker takes at a time is what it says in `ready`. `maxInFlight`
  defaults to `workers × concurrency` for `python` and to the sum over the workers for a
  managed `worker`. For an external worker the pipeline has no bound unless `maxInFlight`
  is set: the pool holds each call to what the worker takes, and the wait for a place is
  counted in `dh.gateway.upstream.duration`, not in `dh.gateway.wait.duration`.
- **A call is not held by the write of its event.** It returns at its deadline, or when
  its client leaves, and the calls that wait to write after it stop waiting at their own
  deadlines. The frame is not cut: its rest is written behind the call, and `cancel` after
  it, so the worker and the other calls on it are untouched.
- **A frozen worker is given up.** When a write makes no progress for
  `workload.stallTimeout` (20 s by default, `0s` for never), the link is ended: a new
  connection for an external worker, a new process for a managed one. An `async` function
  that blocks its event loop takes nothing either, for as long as its code runs; with
  other calls waiting to be written, one that blocks for longer is ended like a frozen
  worker. Its author runs the blocking code in a thread, or raises the setting. Calls in
  flight do not spare a worker: one frozen under calls without a deadline would never be
  found.
- **Streams.** A worker that takes one event at a time is paced by the reader of its
  stream, which is flow control from the client to the handler at no cost in memory. One
  that takes several has a queue for each stream, bounded at 8 MiB: a stream that passes
  it is ended with an error, its client is cut, and the worker is sent `cancel`. The
  protocol has no flow control for one event, so the choice is between this bound and
  holding back every other answer on the connection.
- A plain handler does not see a cancellation. It keeps its place, and its thread, until
  it returns (weak point W18), unless `workload.abandonTimeout` is set.
- **`abandonTimeout`**, off by default, replaces a worker that still handles a call that
  long after nobody waits for it: the call timed out, or its client left. The worker is
  given no new call; the calls on it that are still waited for end first, and are never
  cut; then its process is ended and started again. Until then it does not count as ready.
  It is kept out of use for `abandonTimeout` once more at most: when a call lasts longer,
  the worker takes calls again in the places it has left, and is replaced at the first
  moment nobody waits for any of its calls. While a call that outlasted the wait goes on,
  calls given up do not take the worker out of use again; after it, the next one does. A
  worker that always has a call that is waited for, and is not held back again, is not
  replaced, and loses only the places of the abandoned calls; `timeout` bounds how long a
  call lasts. A worker that answers the abandoned call after all is kept. It needs a
  process that the gateway starts again: it is refused with `restart: never` and for an external worker. A restart costs what `init_context` costs,
  which is why it is opt-in. `dh.workload.abandoned` counts the calls given up whatever
  the setting, and tells whether it is worth it.

**Process model for Python**

- `workers`: number of processes.
- `concurrency` (default 1): requests in flight per process. A plain function with
  `concurrency` 1, the usual case, is served by a blocking loop with no event loop and no
  thread hand-over, which is what makes small requests cheap. With a higher `concurrency`
  plain functions run on a thread pool of that size; `async def` handlers always run on
  the process' asyncio loop.
- `context.worker_id` is a string. Core's serve template calls `start_execution()` on
  worker 0 only (decision D4), so a run is started once whatever the number of workers.
- A worker that was serving and exits is started again at once, then with a backoff from
  1 s to 30 s. After five failed restarts in a row the gateway is no longer live, for good.
- `preload` (default `false`): the function is loaded once and the workers are forked from
  the process that loaded it, so that the model is shared copy-on-write.

**`preload`**

- **One process holds the function.** The gateway starts one Python process, which listens
  on a Unix socket of mode 0600 in a private directory of the gateway, and connects to it
  once for each worker. The process loads the function at the first connection, freezes
  what the collector tracks (`gc.freeze()`), and forks a worker for each connection. To
  the pool such a worker is one like any other, on the worker protocol unchanged.
- **Why a socket and not inherited descriptors.** A worker that ends has to be replaced by
  a new fork, on a new connection. Passing a descriptor to a running process needs
  ancillary data on a Unix socket; connecting to a listener needs nothing, and is what an
  external worker uses.
- **Whose child a worker is.** The loading process's. It tells the gateway, on a pipe it
  was started with, the process id of each worker it forked and how each ended (section 9
  of the [worker protocol](../spec/worker-protocol.md)). The end of a worker is what the
  loading process says and not the end of its connection, which a process that the worker
  started may hold open. A connection that ends with nothing said of its worker for 5 s is
  a worker that is killed and taken for gone.
- **Restart.** A worker that ends is forked again; the function is not loaded again. When
  the loading process ends, its workers are ended with it and the pool starts over, with
  the usual backoff and limit. A fork that fails is the `fatal` of that one connection:
  the other workers and the loaded function stay.
- **A process group for each worker.** A forked worker leads a group of its own, as one the
  gateway starts does. What it started goes with it when it is replaced or ends, and a
  signal to the group of the loading process does not reach it: the gateway ends the
  workers itself when that process is gone.
- **What a fork does not carry.** Threads, connections, event loops and GPU contexts do
  not survive a fork: they are made in `after_fork(context)`, which runs in each worker
  before it is ready, on the loop that serves it when it is `async`. `init_context` must
  be a plain function: an `async` one is refused, since what it makes belongs to an event
  loop that the workers do not have. Threads it leaves running are reported in a warning.
  `context.worker_id` is `"0"` in `init_context` and the worker's own from `after_fork` on.
- **What one worker cannot do to the others.** A forked worker does not run what was
  registered to run at exit before the fork, which releases what all workers share. It
  runs what it registered itself.
- **Stopping.** The loading process passes SIGTERM to its workers, which finish what they
  have in flight, waits for them and exits with 0.
- **A directory to write to.** The socket is made under `TMPDIR`, or `/tmp`. A pod with a
  read-only root file system needs an `emptyDir` there.
- `preload` on a job does nothing, and is said in a warning.
- The saving lasts as long as the workers only read what was loaded: a buffer, an array or
  a tensor stays shared, while small Python objects are copied little by little as their
  reference counts change.

**External workers** (`kind: worker` with `address`)

- **At the start** the gateway connects, and tries again every second while nothing
  listens: it may have started first. The first wait is bounded by `initTimeout`, after
  which the gateway exits with 126. A worker that says `fatal`, speaks another version of
  the protocol or closes the connection before `ready` does not end the wait: its own
  container starts it again, and the gateway connects again. Why the last attempt was of
  no use stays in the detail of `workload.initialized` until the worker is ready.
- **Gates.** `workload.started` is the connection: `pending` with the address and the
  error, `passed`, or `failed` when a gateway that was ready loses it.
  `workload.initialized` is `ready`, with the stages of `status` frames as its detail
  before it.
- **When the connection is lost** the calls in flight fail with `upstream`, the gateway is
  not ready, and it connects again, at once and then every second, for as long as it
  takes. It stays live (section 6.6.6).
- **At a stop** the gateway sends `drain` and closes the connection. It does not send
  `stop`: the worker is not its to end, and a gateway that restarts finds the function
  still loaded.
- **Addresses** are a Unix socket or a loopback address unless `allowRemote`: the protocol
  has no authentication and no encryption. `workers` above 1 and `restart` are refused
  with `address`. TCP connections are probed from both sides after 10 s of silence, every
  5 s, 3 times.
- **The reference worker listens** with `--listen unix:///path` or `tcp://host:port` in
  place of `--fd`, and `--socket-mode` for the mode of the socket. It loads the function
  at the first `hello`, once: later connections get `ready` at once. What connects has 5 s
  to say `hello`. An async function keeps one event loop through all connections, the one
  `init_context` ran on. What is in flight when a connection ends is given up and never
  answered on the next one. On SIGTERM it finishes the event it is handling and exits with
  0. It warns when it listens beyond the loopback.
- With a `concurrency` above 1, a plain handler that a closed connection left running
  keeps its thread until it returns, while the next `ready` announces the full
  concurrency.

**Python package `dhserverless`**

```
py/dhserverless/
  worker.py        service loop: frames in, dispatch to asyncio/threads, frames out;
                   listening and preload modes
  job.py           job entry point: run the handler once and exit (section 6.6.5)
  loader.py        import of the module and resolution of its entry points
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
same protocol if measurements show the need.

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
does not transform. It reads only what it needs for telemetry. The relays are in
`pkg/iface/relay`.

| Interface | Relay | What the gateway reads |
|---|---|---|
| `http` | `httputil.ReverseProxy`, immediate flush, no body buffering, HTTP/1.1 and h2c, Upgrade supported | method, path, status, sizes. The span is named by the method, with the route template of the configuration that matches (section 6.10); the path is its attribute `url.path` |
| `openai` | the same reverse proxy | operation from the path; model, streaming flag, token usage through body observers (section 6.7.1) |
| `openinference` REST | the same reverse proxy | model name and version from the path |
| `openinference` gRPC | `grpc.UnknownServiceHandler` with a pass-through codec: frames are forwarded without decoding | RPC name; `model_name`, `model_version`, `id` by scanning the first protobuf fields, without touching tensor contents |
| `openinference` gRPC, REST-only workload | gRPC ⇄ REST conversion (`translate: true`) | full request (decoded anyway) |
| `extproc` | the same gRPC stream relay | stream lifetime, message count per phase |
| `websocket` | the HTTP relay, with its upgrade | message count and sizes, from the frame heads |

Options, all off by default because they need decoding or buffering:

- `validate: true` on `openinference`: check the tensors before relaying.
- `maxBodySize` on `http` and `openai`: enforced with a counting reader, no buffering.

The gateway answers no relayed route itself: `/v2/health/*`, `/v1/models`, `/health`,
gRPC health and reflection all reach the workload. Probes use `:8082` (section 6.10).

**HTTP relay**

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

**gRPC relay**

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
- **A gRPC status without a message** is the head of the answer and its end at once. It
  is not flushed ahead of the end, as every other head is: a client would see a stream
  that ends without a status.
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
- A client that cancels within 50 ms of its own deadline was ended by that deadline, and
  the relay says so (`DEADLINE_EXCEEDED`, not `CANCELLED`): the client counts its deadline
  from when it sent the call, the gateway from when the call arrived. An answer of the
  workload that arrives in that time is relayed as it is.

**`openinference`**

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

**`extproc`**

- The interface is shown the first bytes of every message of a call, in both directions,
  and asks for the whole only when the phase is not in them. It reads which phase a message
  is of, which is the number of the first member of `ProcessingRequest` or
  `ProcessingResponse` that names one, and nothing of the headers and bodies.
- A stream is one call: its span has the messages each way, the count of each phase Envoy
  asked about, and whether the processor answered the request itself
  (`immediate_response`). The counter `dh.extproc.messages` has direction and phase.
- Health and reflection are relayed like any call. `type` and `processingOptions` are
  refused: the server is the processor. `maxConcurrentStreams` and
  `gracefulShutdownTimeout` keep their meaning, the second as a shorter wait than
  `drainTimeout` and unset by default.

**`websocket`**

- The bytes of the connection are copied both ways, so the handshake, the subprotocol, the
  extensions (compression among them), pings and the closing handshake are between the
  client and the server. A WebSocket ended on each side would negotiate extensions twice
  and frame messages anew. A half-close is kept: a client that ended its side still gets
  what the server answers.
- What the interface adds is a reader of frame heads on the bytes as they pass. It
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

The TVM runtime runs in the gateway (cgo, build tag, one OS thread owning each copy of the
Relax VM) and is a `Workload` that also implements `TensorInvoker` and
`TensorMetadataProvider`.

- gRPC with `raw_input_contents`: the raw bytes are handed to TVM as tensors backed by the
  request buffer; outputs are returned as `raw_output_contents`. No JSON, no per-element
  conversion.
- gRPC with typed `contents` and REST: decoded once, directly into typed tensors.
- `Invoke` takes the JSON form.

In-process is the default on every target (decision D8). The alternative deployment, the
Rust TVM runtime as a `server` workload behind OpenInference pass-through, needs no extra
code and gives crash isolation at the cost of one relay hop.

#### 6.6.5 Run to completion (`job`)

A job is not an event. The gateway starts the workload process, waits for it and exits
with its result. There is no socket, no frame, no pool, no completion message and no
delay at the end.

```
dhgateway run
  └─ run the prepare step, if any (failure: exit 126)
  └─ start the workload process (stdout/stderr inherited, TRACEPARENT in the environment)
  └─ forward SIGTERM/SIGINT, with 30 s to end; enforce the optional timeout, with 5 s to end
  └─ wait; record span, duration and exit code; flush telemetry
  └─ exit with the code of section 4.4
```

**Python.** The generated command is `python3 -u -m dhserverless.job --handler
handler:handler`. It does, in one process:

1. import the handler module (failure: exit 2);
2. build `context`; call `init_context(context)`, then `after_fork(context)`, if defined
   (failure: exit 2);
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
| Signals | sent to the child's process group | not the gateway's concern |
| Zombies | the gateway is a child subreaper and reaps | – |
| stdout/stderr | inherited | – |
| Exit | service: according to `restart` (below), in-flight calls fail with `ErrUpstream`; job: the run is over | calls fail with `ErrUpstream` until the workload is reached again |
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

- `always`: restart it in place with backoff (1 s to 30 s). Default for `python` and
  managed `worker` workloads, where one worker of several died.
- `never`: drain and exit with the child's exit code (1 when that is 0), so Kubernetes
  restarts the container and reports the reason and the restart count. Default for a
  managed `server`: it is the whole workload, and reloading it takes as long as a
  container restart.

What a managed server started goes with it. When the server has exited, the processes left
in its group are killed before it is started again or the gateway exits: a worker that
outlives its parent holds the port and the memory that the next server needs. A stop that
comes while the server is being started stops it too.

#### 6.6.7 Readiness

Readiness is an explicit, ordered list of **gates**. The gateway is ready when every gate
has passed. Each gate has a name, a state and a detail text; all of them are returned by
the health endpoint and logged on every change.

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
  "init_context in 1 of 2 workers".
- At startup `workload.initialized` needs **every** worker. Afterwards the gateway stays
  ready while at least one worker is ready, and reports the reduced capacity in the
  detail text.
- With `preload`, `init_context` runs once in the loading process; the gate passes when
  every forked worker has reported `ready`.
- `init_context` raising, or `initTimeout` expiring, is not "not ready forever": the
  gateway logs the traceback and exits with code 2, so the pod shows the failure.
- Whatever must be finished before traffic belongs in `init_context`. Work it starts in
  the background is not waited for.

**Servers**

`workload.initialized` is made of the checks the configuration names, all repeated every
`period`. Without any, it is the check of the protocol, in the table below.

- `readiness.httpGet`: a path that answers 2xx, asked as it is written, with its query.
- `readiness.models`: for `openai`, `GET /v1/models` answers 200 and lists every given
  name: Core puts there the served model name and the names of the adapters. For
  `openinference`, each model says it is ready.
- `readiness.tcp: true`: a connection, in place of the check of the protocol.
- `readiness.grpc: true`: over gRPC what is asked over HTTP by default; for an interface
  whose protocol defines no check, that the gRPC connection is ready. An `openinference`
  server that has gRPC only is asked over gRPC without it, and so is an `extproc` server.

An `openai` server is asked for `GET /v1/models` by default because it is the one route of
the protocol that says the API is up. An engine without it names a route of its own with
`httpGet`, or asks for `tcp`. An answer of 401 or 403 passes too: an engine started with an
API key protects the route, and the gateway has no credentials to send. With
`readiness.models` it does not pass, since the names cannot be seen.

`httpGet`, `models` and `grpc` are refused at startup when they do not fit the server or
the interface.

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
inference at start. It carries the header `X-DH-Warmup: 1` and does not pass through the
pipeline, so it is not counted as user traffic. An answer that is not 2xx leaves the gate as it is
(`pending` while the gateway starts, `failed` once it had been ready), and the request is
sent again at the next period: an engine that answers 503 while it loads is waited for.

**By workload**

| Workload | `workload.initialized` |
|---|---|
| `python`, managed `worker` | `ready` frame from every process |
| external `worker` | `ready` frame on the connection |
| `server` + `http` or `websocket` | a connection |
| `server` + `openai` | `GET /v1/models` answers 200, or 401 or 403 for want of a key; with `readiness.models`, it also lists them |
| `server` + `extproc` | a gRPC connection: the port may be open before the gRPC server serves on it |
| `server` + `openinference` | `GET /v2/health/ready` or gRPC `ServerReady`; with `readiness.models`, also `GET /v2/models/<name>/ready` |
| `tvm` | model loaded into the VM |
| job | no gates; the health endpoint reports live and ready while the job runs |

**After the first readiness, for servers**

- `readiness.{period, timeout, failureThreshold}` tune the repeated checks.
  `failureThreshold` consecutive failures make the gateway not ready again; `workload.warm`
  is run again only after the workload restarts.
- An external server that can no longer be connected to is taken to have restarted:
  `workload.started` fails, with `workload.initialized` and `workload.warm`, and the
  warm-up request is sent again when it is back. A connection that is refused says so at
  once. One that only takes too long, as with a server under load, does when
  `failureThreshold` of them failed in a row: a warm-up request may cost an inference.
- The connection to a gRPC server is tried again at about the period of the checks, and at
  once when a check fails: with the defaults of gRPC the wait between two attempts grows to
  two minutes, and a server that listens late would be seen that late.
- With `restart: always` the gates go back while the server is started again,
  `workload.warm` included: to `pending` for a gateway that was never ready, to `failed`
  for one that was.

**`initTimeout`** bounds the first wait, all of it: for a server, the checks, the warm-up
request, which is cancelled when the time is over, and the waits between two starts with
`restart: always`. When it passes, the gateway exits (section 4.4) and the log has what
did not pass. It bounds nothing after the first readiness.

**How it is exposed**

| Endpoint | Answer |
|---|---|
| `GET /startup` | 200 once all gates have passed for the first time, then always 200. For a Kubernetes `startupProbe` with a long budget, so slow model loading does not need a loose liveness probe. |
| `GET /ready` | 200 while all gates pass; 503 otherwise and while draining |
| `GET /live` | 200 unless a managed workload exceeded its restart budget (five restarts in a row that did not bring it back) |

All three return the same JSON body, so the reason is visible to a person and to Core:

```json
{
  "ready": false,
  "phase": "starting",
  "gates": [
    {"name": "workload.prepared", "state": "passed", "after": "37.5s"},
    {"name": "workload.started", "state": "passed", "after": "400ms"},
    {"name": "workload.initialized", "state": "pending", "for": "42s",
     "detail": "init_context in 1 of 2 workers"},
    {"name": "workload.warm", "state": "skipped"},
    {"name": "interfaces.listening", "state": "waiting"}
  ]
}
```

- `phase` is `starting`, `ready`, `not ready`, `draining`, or `failed: <reason>`.
- The state of a gate is `waiting`, `pending`, `passed`, `skipped` or `failed`. `after` is
  the time a gate that was pending took to pass; `for` is how long it has been pending or
  failed.
- Each change is one log line, `readiness gate`, with the members `gate`, `state`,
  `detail` and `after`.
- Once the gateway is stopping, a workload no longer changes its gates.

### 6.7 Interfaces

| Interface | Event path | Stream path (pass-through) |
|---|---|---|
| `job` | – | – Run to completion (section 6.6.5). |
| `http` | `net/http` with h2c. Any method and path; query to `fields`; body buffered up to `maxBodySize` (default 4 MiB). A generator return value is sent chunked. | Reverse proxy. |
| `openai` | – | Reverse proxy with GenAI telemetry (section 6.7.1). |
| `openinference` | REST and gRPC servers of the protocol, validation, conversion (section 6.7.3). Uses `TensorInvoker` when available, else the JSON event. A request may have up to 512 MiB; one that becomes an event, up to 63 MiB. | REST proxy, gRPC relay, optional translation. |
| `extproc` | The phases of ext_proc and the processor types `preprocessor`, `postprocessor`, `observeprocessor`, `wrapprocessor`. Each stream has a context. Graceful stop within `gracefulShutdownTimeout` (default 15 s); at most `maxConcurrentStreams` (default 100). | gRPC stream relay. Processor types do not apply. |
| `websocket` | Stream and discrete processors, one for each client. Replies go to the connection that sent the message. Section 6.7.4. | HTTP relay with upgrade. |
| `rtsp`, `mjpeg` | A reader that reconnects, the latest-frame buffer, sinks. Section 6.7.4. | – |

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
  top-level keys only (`model`, `stream`, `temperature`, and the limit of the answer:
  `max_tokens`, `max_completion_tokens` or `max_output_tokens`). It skips over
  values without decoding them, which matters for prompts with inline images. A `null`
  leaves its attribute unset.
- JSON response: the same scanner for `id`, `model`, `usage`, `choices[].finish_reason`.
  An answer that is not 2xx is not read.
- SSE response: the time of the first event that carries output (below); then each event
  is checked with a byte search for `"usage"` and only matching events are parsed.
- An event of a stream that is longer than 256 KiB, as the last event of a response
  that repeats the whole of it, is not held: its usage, model, id and the reasons its
  choices ended are read as its pieces pass.
- A compressed body, of a request or of a response, is not decoded: its attributes are
  left unset and `dh.gateway.observe.skipped` is incremented. The counter has the
  attributes `body` (`request` or `response`) and `reason`: `compressed`, or
  `split_event` for a stream with an event in several data lines, which are read one by
  one.
- A scan error leaves the attribute unset. It never affects the relayed call.

**Telemetry.** OpenTelemetry GenAI semantic conventions, version 1.41.0:

- span attributes: `gen_ai.operation.name`, `gen_ai.provider.name`,
  `gen_ai.request.model`, `gen_ai.request.stream`, `gen_ai.request.max_tokens`,
  `gen_ai.request.temperature`, `gen_ai.response.model`, `gen_ai.response.id`,
  `gen_ai.response.finish_reasons`, `gen_ai.response.time_to_first_chunk`,
  `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`. The operation name uses the
  convention's value where one exists (`chat`, `text_completion`, `embeddings`) and the
  path suffix otherwise;
- metrics: request duration, time to first token of streams, time per output token, token
  usage by type (section 6.10). They carry `error.type` for a call that failed: the status
  of the server, the reason of a gateway error, `client_closed`, or `internal` for a
  defect of the gateway;
- content capture is opt-in and capped, as on every interface.

The choices behind them:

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
- The token usage is the metric the conventions define, `gen_ai.client.token.usage`,
  though it is measured at the server side of the call.
- `/realtime` is relayed as an upgraded connection. The duration of the session is
  recorded, with its messages and their bytes in each direction, read from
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
- A call the gateway refuses before relaying it, for lack of capacity or because it is
  stopping, is in `gen_ai.server.request.duration` with its `error.type`, like one that
  failed later.
- The model in the metrics is the one the server names, not the one the client sent, to
  keep cardinality bounded. This holds only if the server names its own model, as
  llama.cpp's does. An engine that repeats the name of the client would need a bound in
  the gateway, which there is not.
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
metrics are simply absent (decision D6).

**Errors.** Errors produced by the gateway on this interface use the OpenAI error body
(`{"error": {"message", "type", "param": null, "code": "gateway_<reason>"}}`) with the
statuses of section 6.4 and `X-DH-Gateway-Error`, so OpenAI client libraries report them
correctly. Errors from the workload are relayed untouched.

**Sensitive data.** `Authorization` and other credential headers are relayed and never
logged or put on spans. Access-log lines for this interface carry no bodies and no query
strings. The gateway does not check credentials (section 2).

**Attributes.** `port` (default 8080); `observe: usage | route` (default `usage`; `route`
turns body observation off and keeps only path-level telemetry); `provider` (the name of
the engine, unset by default); `maxBodySize` (unset by
default, since multimodal requests are large). Admission is unlimited by default.

#### 6.7.2 Integration profile for Core's OpenAI-like engines

The engines Core starts itself all have the same shape: one container, one command, one
HTTP port, advertised as `<service>/v1` with app protocol `openai`. That is the shape the
`openai` interface expects, so they fit topology T1 with the layer volume. The engine's
command is `workload.command`, bound to the loopback address:

| Runtime | Command and its address | Readiness | Notes |
|---|---|---|---|
| vLLM (text, pooling, speech) | `python3 -m vllm.entrypoints.openai.api_server … --host 127.0.0.1 --port <port>` | `httpGet: /health`, `models: [<served name>, <adapters>]` | `/tokenize`, `/pooling`, `/score`, `/rerank` relayed. The engine's own OTLP traces (`--otlp-traces-endpoint`) nest under the gateway span. |
| SGLang | `/opt/sglang/bin/sglang serve … --host 127.0.0.1 --port <port>` | `httpGet: /health` | – |
| TEI | `text-embeddings-router … --hostname 127.0.0.1 --port <port>` | `httpGet: /health` | `/v1/embeddings` recognised; native `/embed`, `/rerank`, `/predict` relayed: `/rerank` as a known operation, the others with route-level telemetry. |
| Ollama | `entrypoint.sh <model> <alias>`, which starts the server, pulls the model and creates the alias; `OLLAMA_HOST` on loopback | `models: [<alias>:latest]` and a warm-up request | The server listens before the model is pulled, and lists a model, with its tag, before it is in memory. The script names the server's port for its own calls, and has to follow a change of it. Native `/api/*` (NDJSON) relayed with route-level telemetry. |
| KubeAI | not applicable | – | A `Model` custom resource: pods and the `/openai/v1` proxy belong to the KubeAI operator, so Core cannot put a gateway in the pod. |

Warm-up is set per engine (decision D11): on by default only where the engine loads the
model lazily, which is Ollama in this list; off for vLLM, SGLang and TEI, which load
before they listen. A run can override either way.

For each engine:

1. The layer is mounted and `dhgateway run` is the container command; the engine command
   and its arguments are `workload.command`.
2. The engine is bound to `127.0.0.1` on an internal port; the `openai` interface takes the
   port the service exposes, so advertised URLs and feature lists are those of the engine.
3. Container probes point at `:8082` (`/startup`, `/ready`, `/live`), and
   `readiness.models` has the served names.

Images, model download, arguments passed by users, security context (the gateway is a
static binary and runs as any user) and `/metrics` scraping (the path is relayed) are
unaffected.

Limits of the fit:

- Engine-native APIs are relayed but not understood: no model or token attributes for
  Ollama's `/api/*` or TEI's `/embed`. Core advertises only `/v1` for these runtimes.
- Token usage in streams depends on the engine and the client (W22). Where an engine has
  a server option to always include usage, Core can set it; the gateway does not rewrite
  anything.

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
  refused (`INVALID_ARGUMENT`).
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

The window is set by `chunk_bytes`, `max_bytes` and `trim_bytes` (between 1 and
`max_bytes`): the stream is taken in chunks, the window holds the latest ones up to
`max_bytes`, and it is due at the next `processing_interval` (at least 1) whenever a new
chunk has arrived. The URL of a stream is given without its password, in events as in logs
and telemetry. A streamed answer of the function is not delivered: it is ignored, with a
warning.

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
  default is the number of calls the workload takes (`workers × concurrency`).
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

The attributes of a sink sit next to its `kind`. A sink that listens fails the start of
the gateway when its port is taken. One that connects does not fail it when its
destination is not there yet: the `websocket` sink tries again every 5 s and refuses what
it is given meanwhile.

The `rtsp` sink has one more attribute, `rtp_port`: the UDP port it sends RTP from to
clients that ask for the UDP transport, with RTCP on the next one. It is even, 8000 by
default, and 0 serves over TCP only, inside the RTSP connection, which is what
passes a Kubernetes Service. Two `rtsp` sinks in one gateway need different ones; the
error of a port that is taken names the attribute.

A JPEG goes to RTP with the time of its frame, and audio in network byte order. The
`websocket` sink reads its connection, so it answers the pings of its destination and sees
it close. The retries of the `webhook` sink end when the gateway stops.

### 6.8 Lifecycle

Service start:

1. Load and validate config; fail fast (exit 125).
2. Start the health server (not ready).
3. Run the prepare step, if any (failure: exit 126).
4. Start managed workloads, or connect to external ones; wait for the workload gates of
   section 6.6.7 (`initTimeout`, default none).
5. Start interfaces. Mark ready.

Service stop (signal):

1. Mark not ready; interfaces stop accepting new work.
2. Wait for in-flight calls, bounded by `drainTimeout` (default 20 s). An upgraded
   connection that an interface relays, such as a `/realtime` session, is a call in
   flight: it is waited for. What is left when the time is over is cut, and has 2 s to
   unwind.
3. Stop managed workloads: workers by the `stop` frame, and SIGKILL after 5 s; a server by
   SIGTERM, and SIGKILL after 10 s.
4. Flush telemetry (2 s). Exit.

The worst case is the sum of these: with the defaults, a pod with a managed server needs a
grace period above 34 s.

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

  # python, worker, server, command: run to completion before the workload starts
  prepare: {command: ["/bin/bash", "prepare.sh"], timeout: 0s}

  # worker, when not started by the gateway
  address: unix:///run/worker.sock    # or tcp://127.0.0.1:7000

  # server: where it listens
  http: http://127.0.0.1:9090         # or unix:///run/server.sock
  grpc: 127.0.0.1:9001

  # admission and deadlines, for every kind except command
  maxInFlight: 0                      # default by kind, below; 0 = unlimited
  queueTimeout: 10s
  timeout: 0s                         # per call; 0 = none
  initTimeout: 0s                     # python, worker, server; 0 = none
  stallTimeout: 20s                   # python, worker: no progress of a write for this long; 0 = never
  abandonTimeout: 0s                  # python, worker: replace a worker still at a call given up this long ago; 0 = never
  readiness:                          # server only; section 6.6.7
    httpGet: /health
    models: [my-model]
    grpc: false                       # ask over gRPC
    tcp: false                        # ask for a connection only
    warmup:
      path: /v1/chat/completions
      method: POST                    # default
      contentType: application/json   # default
      body: {...}
      timeout: 5m                     # default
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
    routes: ["/items/{id}"]           # http: templates that name the requests in telemetry

health: {address: ":8082"}
metrics: {prometheus: false}          # opt-in scrape endpoint on the health port
log: {level: info, accessLog: false}
drainTimeout: 20s
```

- `maxInFlight` defaults to `workers × concurrency` for `python`, to the sum of what the
  workers announce for a managed `worker`, to `workers` for `tvm`, and to no limit for a
  `server` and for an external worker.
- `tvm` takes `modelDir` and `numThreads`, which default to the `TVM_MODEL_DIR` and
  `TVM_NUM_THREADS` environment variables, the first then to `/shared/model`, and
  `workers`, the copies of the model (default 1). Each copy runs one inference at a time.
- With an `openinference` interface `queueTimeout` defaults to 60s instead of 10s: an
  inference may take long, and clients of a model server expect to queue for it.
- `extproc` requires `type` and `port`. `processingOptions`, when given, replace the
  defaults as a whole: an option left out is off.
- A `sink` is flattened like an interface: its attributes sit next to `kind`.
- `websocket` requires `websocket_addr`; `max_clients` is optional (section 6.7.4).
  `rtsp` requires `rtsp_url` and `mjpeg` requires `url`; `mjpeg` takes `idle_timeout`
  and the `rtsp` sink `rtp_port`.
- The schema is [pkg/config/dh-gateway.schema.json](../../pkg/config/dh-gateway.schema.json).
  It is normative where it differs from the excerpt above, and it also encodes the
  support matrix of section 6.2.
- Unknown keys, unknown kinds and unsupported interface × workload combinations fail at
  startup with exit 125. `dhgateway validate` runs the same checks without starting
  anything, for use in Core's tests.
- Environment overrides for standalone use: `DH_CONFIG`, `DH_HANDLER`, `DH_UPSTREAM`,
  `DH_HTTP_PORT`, `DH_WORKERS`, `DH_HEALTH_ADDR`, `DH_LOG_LEVEL`, `DH_METRICS_PROMETHEUS`,
  `DH_PYTHON`. `DH_HANDLER` and `DH_WORKERS` apply to a `python` workload, `DH_UPSTREAM` to
  a `server`, where it replaces `workload.http`. The log level also reaches the Python
  processes.
- With no config file: `DH_HANDLER` set starts a Python function on an `http` interface;
  `DH_UPSTREAM` set starts a pass-through `http` interface. A `DH_CONFIG` that names a
  missing file is an error all the same. The address of `DH_UPSTREAM` is held to the same
  rule as in a file: loopback or a Unix socket, unless the file has `allowRemote`.

### 6.10 Health, telemetry, logging

**Health (`:8082`)**

| Path | Answer |
|---|---|
| `GET /startup`, `GET /ready`, `GET /live` | the readiness gates of section 6.6.7, with a JSON body that names the gate that is pending |
| `GET /metrics` | Prometheus text, only when enabled with `metrics.prometheus: true` or `DH_METRICS_PROMETHEUS=true` (decision D10). OTLP stays the default export. |

`dhgateway healthcheck` performs the probe and exits 0 or 1.

**Telemetry**

- OpenTelemetry Go SDK, configured only through the standard `OTEL_*` variables. Off when
  no exporter is configured.
- Resource: `service.name` (from `OTEL_SERVICE_NAME`, else `name`), `dh.project`,
  `dh.run.id`. Instrumentation scope: `digitalhub.serverless.gateway`.
- One span per call on either path, named by `Call.Operation`, with attributes by
  interface: the HTTP conventions for HTTP calls, the RPC conventions for gRPC, GenAI for
  `openai`, messaging for the media interfaces (`rtsp`, `mjpeg`, `websocket` with a
  function). The calls of `extproc` with a function are named by the phase. One span per
  job run.
- **Route templates.** The path of a request to `http` has no bounded set of values, so its
  span is named by the method. `routes` gives templates in the syntax of Go's `net/http`
  patterns, without a method: `/items/{id}`, `/files/{path...}`, `/static/`, `/{$}`. A
  request that matches one is named `GET /items/{id}` and has `http.route`, on the span and
  in the metrics; the most specific template wins. Templates name requests and refuse none,
  with a function and in front of a server alike. A path that only lacks the final
  slash of a template, `/static` for `/static/`, does not match it. `openinference` REST has
  the `http.route` of its protocol.
- **Media.** An item that the gateway takes from a source is a message that the workload
  processes: a span of kind consumer named `process <interface name>`, with
  `messaging.system` (the kind of the interface), `messaging.operation.name` and `.type`
  (`process`), `messaging.destination.name` (the name of the interface),
  `messaging.message.id` and `messaging.message.body.size`. `dh.media.item` says what the
  item is (`frame`, `window`, `segment`, `message`); `url.full` and, for `rtsp`,
  `dh.media.type` describe the source.
- Incoming trace context is honoured and always propagated to the workload: the
  `traceparent` field of worker frames, the `traceparent` header for HTTP and gRPC, the
  `TRACEPARENT` and `TRACESTATE` environment variables for jobs, which the gateway reads
  its parent from and sets for the workload. A workload that
  is instrumented itself produces child spans.
- Metrics:

| Metric | Type |
|---|---|
| `http.server.request.duration` | histogram; every HTTP request served: `http`, `openai`, `openinference` REST with any workload, and `websocket` in front of a server. With `http.route` where it is known |
| `http.server.active_requests` | up-down counter, the same calls |
| `http.server.request.body.size`, `http.server.response.body.size` | histogram, the same calls |
| `rpc.server.duration` | histogram, in milliseconds as the conventions have it; every gRPC call served, relayed or not: `openinference` and `extproc`. A stream is one call. A method that is not one of the protocol of the interface, of health or of reflection is recorded as `_OTHER`, whatever becomes of the call: clients cannot make time series |
| `gen_ai.server.request.duration`, `gen_ai.server.time_to_first_token`, `gen_ai.server.time_per_output_token` | histogram (`openai`) |
| `gen_ai.client.token.usage` by `gen_ai.token.type` | histogram (`openai`) |
| `dh.gateway.upstream.duration` | histogram, time spent in the workload |
| `dh.gateway.wait.duration` | histogram, time waiting for admission |
| `dh.gateway.rejected` | counter, by reason (`busy`, `timeout`, `upstream`, `shutdown`, `too_large`) |
| `dh.gateway.observe.skipped` | counter, bodies that could not be observed |
| `dh.websocket.messages`, `dh.websocket.message.bytes` | counters, by direction: the messages of relayed WebSocket connections (`websocket` in front of a server, `/realtime` of `openai`) |
| `dh.extproc.messages` | counter, by direction and phase: the messages of relayed external processor streams |
| `dh.events.dropped` | counter, media frames dropped: replaced by a newer one before the workload could take them |
| `dh.job.duration` | histogram, with the exit code |
| `dh.workload.ready` | gauge; 1 while `GET /ready` answers 200, else 0 |
| `dh.workload.startup.duration` | histogram, by gate (`dh.gate`); how long a readiness gate was pending before it passed for the first time |
| `dh.workload.restarts` | counter; processes of the workload started again. A connection made again to an external workload is not one |
| `dh.workload.abandoned` | counter; calls that nobody waited for any more while a worker still handled them |

The four `dh.workload.*` metrics have the attribute `dh.workload.kind`.

- Python: nothing to call and nothing shipped. The spans and metrics of a call come from
  the gateway. A function that has the OpenTelemetry API installed gets the gateway's span
  as the parent of its own.

**Logging**

- Gateway: `log/slog` JSON on stdout. One access-log line per call (level debug by
  default, info with `log.accessLog: true`).
- Python worker: JSON on stdout with the same keys plus `worker_id` (not in a job),
  `trace_id`, `span_id`. Logs do not travel over the socket.
- Other workloads: their output is passed through unchanged.

### 6.11 Images and deployment topologies

Images:

- The two layers (`Dockerfile.layer`, targets `layer` and `layer-sdk`) have the layout
  of section 4.1. The full image (`Dockerfile.handler`) places the same tree at the same
  path, with the SDK installed in place of its wheels, so one config works for all three.
- `HEALTHCHECK CMD <root>/bin/dhgateway healthcheck`.
- The images run as user 8877.

Two things the gateway does need cgo and a native library, and are left out of the
default, static build. Each is a build tag. A gateway built without `tvm` refuses a
`tvm` workload at startup, with exit 125. One built without `openh264` accepts video,
because what a camera sends is known only in a session (section 6.7.4):

| Build tag | What it adds | Which image has it |
|---|---|---|
| none | – | the two layers (`Dockerfile.layer`), whose gateway is mounted into images of any base and so stays a static binary; the full image (`Dockerfile.handler`) as it is published |
| `openh264` | H.264 given as JPEG frames by `rtsp` (`video_output: jpeg`), with libopenh264 | no published image. The full image built with `--build-arg WITH_OPENH264=true`: it owns its base, and build stage and image share one Debian release |
| `tvm`, and `cuda` with it | the `tvm` workload, with the TVM runtime | the TVM images (`images/tvm`), which hold nothing else |

The H.264 decoder is opt-in at build time because of the patents on the
codec and not because of the code: an image with a distribution's OpenH264 distributes a
decoder that Cisco's licence for its own binaries does not cover
([docs/openh264.md](../openh264.md)). So one configuration works for the layers and the
full image. All read MJPEG over RTSP, and H.264 undecoded with `video_output: h264`;
none gives H.264 as JPEG frames unless the full image was built for it.

`Dockerfile.cgo` is the image these builds are tested in: the Go toolchain, the
TVM runtime compiled from the pinned release, compiled test models and OpenH264
([test/cgo](../../test/cgo/README.md)). It is a development tool and is not published.

Topologies:

| Topology | How | Needs |
|---|---|---|
| **T1. Managed child, same container** (default) | The gateway is the container's main process and starts the workload. Delivered as the full image or as the layer volume mounted into any image. | For an image that is not this repository's: mount the layer and put the gateway in front of the command. |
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
| S3 | Existing servers become first-class | KServe-style model servers, OpenAI-compatible LLM servers, the Rust TVM runtime or a custom container run unchanged behind pass-through and gain the common functions. One gateway fits Core's function, container and model-serving runtimes. |
| S4 | Small, explicit workload contract | Two ways to reach a service workload: the worker protocol for events, pass-through for servers. The Python worker is a reference implementation with its own tests; interfaces are tested against a fake workload. |
| S5 | Isolation | User code is out of the gateway process. A crash is reported as 502 and the workload restarted; the gateway keeps answering health while a model loads. |
| S6 | Efficiency where it counts | Raw bodies on the Python path, multiplexed requests, one worker pool, no per-request telemetry in Python, typed tensors for TVM, frame relay without decoding for gRPC pass-through. |
| S7 | Clean contract with Core | One config file with a schema and a `validate` command, a relocatable layer, a worker with nothing to install. |
| S8 | Extensible | An interface kind is one package and one entry in a table; the capability interfaces let a new binding or protocol be added without changing the others. |
| S9 | Jobs are trivial | Start a process, wait, exit with its code. No pool, socket, event, completion message or delay. The failure modes of a job are those of a process. |
| S10 | LLM serving without an API to maintain | `openai` relays every path and only observes. New endpoints work without a gateway release; GenAI telemetry comes without touching the server. |

### 7.2 Weak points and mitigations

| # | Weakness | Impact | Mitigation |
|---|---|---|---|
| W1 | **Overlap with existing proxies.** In pass-through the gateway does what Envoy, a mesh, an LLM gateway or OTel auto-instrumentation already do. | Risk of maintaining an under-featured proxy; pressure to add routing, TLS, auth, retries, token quotas. | Hard scope limit (section 2 non-goals): one upstream, same pod, protocol-aware only for the listed interfaces. Bypass topology (T3) is a supported choice. New common functions need a design note showing they cannot live in the platform's ingress or mesh. |
| W2 | **Extra hop in pass-through.** | Added latency, CPU and copies; worst for large tensors, token streams and ext_proc, which is already a hop from Envoy. | No decoding and no buffering on the stream path; gRPC frames relayed with a pass-through codec; Unix sockets to the workload; kept-alive connections. Overhead budget as acceptance criteria (section 8). T3 for paths that cannot afford it. |
| W3 | **Transparency is leaky.** HTTP (hop-by-hop headers, `100-continue`, trailers, upgrades, SSE flushing, HTTP/1.1 vs 2) and gRPC (deadlines, metadata, trailers, compression, max message size, keepalive, health, reflection) have many edge cases. | Bugs that users see as "the platform broke my service". | Use proven building blocks (`httputil.ReverseProxy`, the `UnknownServiceHandler` relay pattern) instead of custom parsing. A conformance suite per protocol runs the same client against the workload directly and through the gateway and compares results (section 8). The gateway never answers a relayed route itself. |
| W4 | **Several paths and a growing matrix.** Event path, stream path, run to completion; 8 interfaces × 5 workload kinds, less the event-to-server combinations that were excluded (D5). | Combinatorial tests; subtle differences between paths. | One mandatory interface plus optional capabilities; one pipeline for both call paths. A published support matrix (section 6.2); unsupported combinations fail at startup. A shared contract test suite runs against every binding with a reference echo workload. Combinations are added only with a named use case. |
| W5 | **Outside-in telemetry.** The gateway sees calls, not what happens inside the workload. Semantic attributes need decoding. A workload that is also instrumented reports the same metrics. | Less detail than in-process instrumentation; possible double counting. | Trace context is always propagated, so workload spans nest under the gateway span. Cheap partial reading (path, RPC name, leading protobuf fields, top-level JSON keys). Gateway metrics carry their own instrumentation scope and `dh.gateway.*` names for what is gateway-specific. |
| W5 | **Outside-in telemetry.** The gateway sees calls, not what happens inside the workload. Semantic attributes need decoding. A workload that is also instrumented reports the same metrics. | Less detail than in-process instrumentation; possible double counting. | Trace context is always propagated, so workload spans nest under the gateway span. Cheap partial reading (path, RPC name, leading protobuf fields, top-level JSON keys). Gateway metrics carry their own instrumentation scope and `dh.gateway.*` names for what is gateway-specific. |
| W6 | **Readiness is two things.** Gateway up does not mean workload ready. | Traffic to a workload that is still loading; wrong probe config. | Readiness is a list of named gates (section 6.6.7): Python is ready only after `init_context` returned in every worker, an OpenAI server only when its models are listed and, optionally, a warm-up request was answered. Ports open after the gates. `/ready` names the gate that is pending. |
| W7 | **Lifecycle coupling.** As a parent (T1) the gateway has init duties and shares the container's memory limit; as a sidecar (T2) start and stop order are not guaranteed, the gateway cannot manage the workload, and Core must emit two containers. | Zombie processes, lost exit codes, the gateway killed with the workload on OOM, calls cut at shutdown in T2. | T1 is the default: signal forwarding, child subreaper, exit-code propagation implemented once in `pkg/supervisor` and shared by services and jobs. Bounded gateway memory: no buffering on the stream path, capped frames, and a soft limit of the Go runtime set at start from the memory limit of the container (cgroup v1 or v2): half of it, or nine tenths when the workload is in another container. `GOMEMLIMIT` overrides it. T2 is limited to services with an external workload; readiness gates cover the start order, and a native sidecar declaration is available where the stop order matters (section 6.11). |
| W8 | **Back-pressure can fight the workload.** A concurrency limit in front of a server that batches lowers its throughput. | Slower LLM and model servers. | Limits default to unlimited for `server` workloads; on only for the Python pool, where they map to real capacity. In-flight and wait metrics make the effect visible. |
| W9 | **Uneven abstraction.** `rtsp` and `mjpeg` are source adapters, `job` is a lifecycle, the others are proxies. | A model that promises more than it delivers. | The matrix states it explicitly. Media interfaces support the event path only. `job` is defined as run to completion and uses neither the pipeline nor a binding protocol. |
| W10 | **In-process TVM breaks the "gateway only relays" rule.** cgo, shared crash domain, GPU libraries in the gateway image, separate build matrix. | A TVM fault takes the gateway down; more image variants. | TVM stays behind a build tag and the same `Workload` interface, so the generic gateway is unaffected. The out-of-process alternative (Rust runtime, pass-through) works with no extra code, where crash isolation matters more than the hop. |
| W11 | **A new config schema to get right.** `workload`, `interfaces`, probes, addresses, limits. | Drift between Core and the gateway; misconfiguration. | Strict defaults so the common cases are three lines. Published JSON schema, `dhgateway validate` in Core's tests, precise startup errors, a `version` field for later evolution, loopback-only addresses unless opted out. |
| W12 | **A public worker protocol must be kept stable.** External implementers and version skew between gateway and worker. | Breaking changes become costly. | Version in `hello`/`ready`, unknown keys ignored, a conformance test for workers. Only the Python worker is supported by us; it ships in the same layer as the gateway, so the two cannot skew. |
| W13 | **Blast radius.** Every workload kind depends on one component. | A gateway bug affects all runtimes. | Small core, high coverage on pipeline and supervisor, recorded behaviour tests of the handler API, images pinned per Core version, T3 as an escape. |
| W14 | **Security surface.** The gateway parses untrusted input and can start commands and dial addresses from config. | Misconfiguration could expose or reach unintended endpoints. | Config comes from Core only. Loopback and Unix-socket addresses by default; no TLS termination and no credentials handled; credential headers never logged; managed workers on inherited descriptors, and the socket of `preload` created with mode 0600 in a directory only the gateway's user can enter; no privilege changes. |
| W16 | **User code that depends on Nuclio** (`from nuclio_sdk import …` at run time, `call_function`). | The function fails to start. | No alias is shipped (D2). The fix is one line: import from `dhserverless`, or add `nuclio-sdk` to the function's requirements, which works because responses are accepted by shape. The failure is an `ImportError` at start, reported through the `workload.initialized` gate and exit code 2, not a silent misbehaviour. `call_function` raises a clear `NotImplementedError`. |
| W17 | **`fork` after init** breaks CUDA and background threads. | Crashes with `preload`. | Opt-in, `after_fork` hook, a warning for threads left running, documented. |
| W18 | **A sync Python handler ignores cancellation** and holds a slot. | Capacity lost after client timeouts. | Stated in the documentation. An `async def` handler is cancelled; for a plain one, `workers` and `concurrency` leave room for calls that were given up, the opt-in `abandonTimeout` replaces the process (section 6.6.1), and `dh.workload.abandoned` counts the calls. |
| W19 | **One contract, two repositories.** The gateway has no compatibility layer for other configurations and paths. | An image runs only under a Core that writes this contract. | Core selects the image and the layer version in its own configuration. The configuration has a `version`, and `dhgateway validate` runs in Core's tests. |
| W20 | **The OpenAI API is a vendor-defined, moving target**, and compatible servers diverge from it. | A gateway that knows the API lags behind and rejects or mangles requests. | Relay everything; recognition is a table that only affects telemetry. Unknown paths are generic HTTP. Conformance tests use the official client against real servers, directly and through the gateway. |
| W21 | **Observing bodies is not free and not always possible.** Top-level JSON scan on large multimodal prompts; compressed bodies; multipart. | CPU on the relay path; missing attributes. | The scanner does not decode values and keeps no copy; its cost is measured (section 8). `observe: route` turns body observation off per interface. Compressed bodies are skipped and counted. |
| W22 | **Token usage is absent from streams unless the client asks.** | Incomplete usage metrics, exactly for the most common call. | Stated in the documentation; no silent request rewriting. The gateway does not add the option (D6). Time to first token and durations are always available. |
| W23 | **Prompts, completions and API keys pass through the gateway.** | Leak through logs or traces. | Credential headers are never recorded. Content capture is opt-in, capped, and off by default. Access logs contain no bodies and no query strings for this interface. |

### 7.3 Assessment

The generalization is sound if the gateway stays small. Its value is highest where it
adapts a protocol (S2) or where the workload has no telemetry of its own (S1, S3, S10). It
is lowest for a well-instrumented server behind an existing mesh, where T3 is the honest
answer. The two points that most need discipline are W1 (scope) and W3 (transparency):
both are addressed by not writing protocol code that proven libraries already provide,
and by measuring pass-through against a direct connection. The `openai` interface
is where W1 is tested most, because every LLM gateway feature is a plausible
request; the non-goals of section 2 are the answer.

## 8. Validation

**Functional**

| Suite | What it holds |
|---|---|
| [test/behaviour](../../test/behaviour/README.md) | the Python handler API: JSON auto-decode, return values, exceptions, job outcomes, 503 on a full pool, compared with recorded cases |
| [test/conformance](../../test/conformance) | transparency: for each pass-through protocol the same client runs against the workload directly and through the gateway, and what it sees must match. Chunked and SSE responses, large uploads, `100-continue`, upgrades, client cancellation, gRPC deadlines, metadata, trailers, compression, message sizes, health and reflection |
| [test/worker](../../test/worker/README.md) | a worker against the worker protocol, section by section. It runs on the reference worker and on a second one in Go, managed and listening, and can be pointed at any other |
| [test/openai](../../test/openai) | the official Python client, directly and through the gateway, against a scripted server and a real one |
| [test/openinference](../../test/openinference) | clients of the Open Inference protocol, directly and through the gateway |
| [test/sidecar](../../test/sidecar/README.md) | topology T2 |
| [test/cgo](../../test/cgo/README.md) | the TVM runtime and the H.264 decoder, in their builds |
| end-to-end tests of [cmd/dhgateway](../../cmd/dhgateway) | the executable: configuration, gates, exit codes, signals, jobs that raise, time out or ignore SIGTERM |

**Performance.** [test/bench](../../test/bench/README.md) has the scenarios, the runner
and the recorded results: functions over HTTP (1 KB, 1 MB, asynchronous with simulated
I/O), tensors over REST and gRPC, media, a no-op job, the memory of an idle service with
and without `preload`, image and binary sizes; and each pass-through path next to a direct
connection.

**Acceptance**

- The functional suites pass; the conformance suites show no difference.
- A no-op job takes less than 1 s from start to exit.
- Pass-through adds at most 0.3 ms to the p50 latency of 1 KB HTTP and unary gRPC on
  loopback, on connections that are kept busy.
- The first event of a stream comes at most 0.2 ms later at the median than through a
  plain reverse proxy, the one of the Go standard library in a process of its own, as
  the mean of at least six rounds that alternate the two. It is not compared with a
  direct connection: a stream that waits for its first event lets every process on the
  way go idle, and waking one more costs 0.3 ms or more on the reference laptop even
  when all it does is copy bytes.
- Throughput with a 5 MB prompt is at most 3% below that of the same plain reverse proxy,
  as the mean of at least eight rounds that alternate the two. It is not compared with a
  direct connection: what a hop costs there depends on how the server reads the body, and
  is the same for any proxy. In front of a server that does no work, a hop that takes as
  long as the server halves a closed loop: there the cost is stated in CPU per request.
- The events of a stream are not delayed with respect to each other.
- The memory of the gateway does not depend on the size of what it relays.

What was measured against these criteria is in the
[plan and status](serverless-gateway-plan.md) document, section 5.

## 9. Decisions

The numbers are stable identifiers, as those of section 7 are. D7 and W15 are not used.

| # | Question | Decision |
|---|---|---|
| D1 | Names | Binary `dhgateway`; layer mounted at `/opt/dh` by default; config file `dh-gateway.yaml` (fallback location `/etc/dh/dh-gateway.yaml`); Python package `dhserverless`. |
| D2 | `nuclio_sdk` imports in user code | No alias. Users import from `dhserverless`, or add `nuclio-sdk` to their requirements. |
| D3 | Default `concurrency` | 1 for every handler, sync or async. Higher values are an explicit setting per function. |
| D4 | `start_execution()` with several workers | Core's serve template calls it on worker 0 only (`int(context.worker_id) == 0`; the id is a string). |
| D5 | Events to a plain HTTP server | Excluded. `server` workloads are pass-through only; a combination that would need events is a configuration error. CloudEvents if it is needed later. |
| D6 | Token usage for `openai` streams when the client does not ask for it | Not added. The gateway does not rewrite requests or responses. |
| D8 | TVM default | In-process `tvm`, on every target. The Rust runtime behind pass-through is a supported alternative. |
| D9 | Sidecar topology (T2) | Supported, next to the managed-child topology (T1). Services with an external workload only; Python functions and jobs stay in T1. |
| D10 | Prometheus scrape endpoint | Opt-in `GET /metrics` on the health port; OTLP is the default. |
| D11 | Readiness warm-up for OpenAI engines | Per engine: on by default for engines that load lazily (Ollama), off for vLLM, SGLang and TEI. Overridable per run. |
| D12 | Requirements installation at start | The gateway is the container command and runs Core's launcher script as the workload's prepare step, visible as a readiness gate. No packaging logic in the gateway. |
| D13 | Worker count Core emits for Python services | `workers: 1`: each further worker is another process with its own copy of what the function loads. More workers are a deliberate setting per function. |
