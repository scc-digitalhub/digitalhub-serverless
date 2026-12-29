# Digital Hub Serverless

[![license](https://img.shields.io/badge/license-Apache%202.0-blue)](https://github.com/scc-digitalhub/digitalhub-core/LICENSE) ![GitHub Release](https://img.shields.io/github/v/release/scc-digitalhub/digitalhub-serverless)
![Status](https://img.shields.io/badge/status-stable-gold)

A gateway that puts a function, a compiled model, or a server that already speaks a
protocol, behind the protocols DigitalHub Core exposes it with. The product is a set of
images used to run

- serverless jobs in a Kubernetes cluster (`job` interface),
- functions as APIs (`http` interface),
- model servers over the Open Inference Protocol v2 (`openinference` interface),
- traffic processing tasks as extensions (`ext_proc`) to an Envoy proxy (`extproc` interface),
- functions over live media and message streams (`websocket`, `rtsp`, `mjpeg` interfaces, with sinks),
- servers that exist already, with the gateway in front: an HTTP service, an engine of
  the OpenAI APIs such as vLLM (`openai` interface), a model server of the Open Inference
  protocol. See [Servers behind the gateway](#servers-behind-the-gateway).

The gateway is one Go binary, `dhgateway`. It starts the Python function in worker
processes and turns what arrives on an interface into events for it, or relays to a
server without changing anything. To both it adds what every service needs: health and
readiness, limits and timeouts, OpenTelemetry traces and metrics, structured logs, a
clean stop. The [design document](docs/design/serverless-gateway.md)
describes it in full; this page is the reference for using it.

## Quick start

A function and its configuration:

```python
# handler.py
def init_context(context):          # optional, once per worker process
    context.greeting = "hello"

def handler(context, event):
    context.logger.info_with("called", path=event.path)
    return {"greeting": context.greeting, "you_sent": event.body}
```

```yaml
# dh-gateway.yaml
version: 1
workload: {kind: python, handler: "handler:handler", workers: 1}
interfaces:
  - {kind: http, port: 8080}
```

Run it from a checkout, with the function's directory and the worker package of this
repository on `PYTHONPATH`:

```bash
PYTHONPATH=$PWD:$PWD/py go run ./cmd/dhgateway run --config dh-gateway.yaml
curl localhost:8080/anything -H 'Content-Type: application/json' -d '{"a": 1}'
curl localhost:8082/ready
```

In the images the gateway is the container command and reads `/etc/dh/dh-gateway.yaml`.

| Command | Use |
|---|---|
| `dhgateway run [--config <file>]` | run. The file is given by the flag, else by `DH_CONFIG`, else it is `/etc/dh/dh-gateway.yaml` |
| `dhgateway validate --config <file>` | check a configuration without starting anything; exit 0 or 125 |
| `dhgateway healthcheck` | ask the local health endpoint; exit 0 or 1 (Docker `HEALTHCHECK`) |
| `dhgateway version` | version and build tags |

## Configuration

One YAML file. Its schema is [pkg/config/dh-gateway.schema.json](pkg/config/dh-gateway.schema.json),
with valid and invalid examples in [pkg/config/testdata](pkg/config/testdata); unknown keys
and unsupported combinations are refused at startup with exit code 125.

```yaml
version: 1
name: my-function                 # optional; the default OpenTelemetry service name

workload:
  kind: python                    # python, worker, server, command (jobs) or tvm
  handler: handler:handler        # module:function
  workers: 1                      # Python processes
  concurrency: 1                  # calls in flight in each process: threads for def, the event loop for async def
  preload: false                  # true: init_context runs once, and the workers are forked from that process
  queueTimeout: 10s               # how long a call waits for a free worker; then 503
  timeout: 0s                     # per call; 0 for none
  initTimeout: 0s                 # for init_context; 0 for none
  stallTimeout: 20s               # a worker that takes nothing for this long is frozen; 0 for never
  abandonTimeout: 0s              # replace a worker still busy this long after its caller gave up; 0 for never
  prepare: {command: ["/bin/bash", "prepare.sh"]}   # run once before the workers start

interfaces:
  - kind: http                    # job, http, openai, openinference, extproc, websocket, rtsp, mjpeg
    name: api                     # optional; the default is the kind
    port: 8080                    # the attributes of the kind sit next to it
    routes: ["/items/{id}"]       # http, optional: templates that name the requests in traces and metrics

health: {address: ":8082"}
metrics: {prometheus: false}      # true adds GET /metrics on the health port
log: {level: info, accessLog: false}
drainTimeout: 20s
```

The attributes of an interface, and of its sink, are written next to `kind`: there is no
`attributes:` level. A workload of kind `tvm` serves a compiled model without Python; see
the [TVM runtime guide](pkg/workload/tvm/README.md). A workload of kind `server` is a
process that already serves the protocol; see
[Servers behind the gateway](#servers-behind-the-gateway). A workload of kind `worker` is
a function that is not Python, or that runs in a container of its own; see
[Workers](#workers).

Environment overrides: `DH_CONFIG`, `DH_HANDLER`, `DH_UPSTREAM`, `DH_HTTP_PORT`,
`DH_WORKERS`, `DH_HEALTH_ADDR`, `DH_LOG_LEVEL`, `DH_METRICS_PROMETHEUS`, `DH_PYTHON` (the
interpreter of the workers). With no configuration file, `DH_HANDLER` makes the gateway
serve that handler on an `http` interface, and `DH_UPSTREAM=http://127.0.0.1:9000` makes
it an `http` interface in front of the server at that address.

## Python handler API

- `init_context(context)` is optional and runs once in each worker process.
- `after_fork(context)` is optional and runs once in each worker, after `init_context`
  and before the worker takes its first event. It may be `async`. It is where a function
  sets up what belongs to one worker; with `preload`, below, that is a different process
  from the one `init_context` ran in. Without `preload` it follows `init_context` in the
  same process, and a job runs it too: a function that has one works the same whatever
  the setting.
- `handler(context, event)` can be `def` or `async def`.
- An `async def` handler must not block its event loop: no `time.sleep`, no long
  computation or inference called directly, no blocking client. While such code runs
  the worker reads nothing, and the other calls it has in flight make no progress. To
  the gateway that is what a frozen worker looks like: after `stallTimeout` (20 s by
  default) without the worker taking an event that waits to be written to it, the
  gateway ends the worker and starts it again, and the calls in flight fail with 502.
  Run blocking code in a thread (`await asyncio.to_thread(...)`), or write the handler
  as a plain `def`, which runs on threads when `concurrency` is above 1. If the code
  cannot be moved, set `stallTimeout` above the longest time it blocks, or to `0s` for
  never; a worker that is truly frozen is then found only by the deadline of its calls.
- A plain `def` handler cannot be interrupted. When its caller gives up, because of
  `timeout` or because the client left, it goes on and keeps its place in the worker until
  it returns. With `abandonTimeout: 30s` a worker still at such a call 30 seconds later is
  replaced: it takes no new call, finishes those that are still waited for, and its
  process is started again, which runs `init_context` again (not with `preload`). Meanwhile
  it does not count as ready. With `concurrency` above 1, other calls on the worker may
  last longer than another 30 seconds: they are not cut, the worker takes calls again in
  the places it has left, and it is replaced as soon as nobody waits for any of its calls.
  A `timeout` bounds how long that can take; the default is none. `abandonTimeout` cannot be used with
  `restart: never`, nor with a worker at an `address`. The metric `dh.workload.abandoned`
  says how often calls are given up.
- The worker package, `dhserverless`, uses only the standard library: nothing is
  installed for it.

**Several workers and one model: `preload`.** Each worker is a process, and by default
each runs `init_context`: with a model of 500 MB and `workers: 2`, a gigabyte. With
`preload: true` one process loads the function and runs `init_context`, once, and the
workers are forked from it. What `init_context` left in memory is in every worker
without having been loaded again, and stays shared between them for as long as they only
read it: the same two workers hold 550 MB together. A worker that ends is replaced by
another copy, in milliseconds, without loading anything.

```python
def init_context(context):              # once, before the workers exist
    context.model = load_model("/shared/model")

def after_fork(context):                # optional: in each worker, before it is ready
    context.session = open_connection() # what a fork does not carry over
    numpy.random.seed()                 # each worker its own random numbers

def handler(context, event):
    return context.model.predict(event.body)
```

What to know before turning it on:

- A fork copies the memory of a process, and nothing else of it. Threads that
  `init_context` started do not exist in the workers (the gateway logs a warning when it
  leaves any running); connections and file descriptors are shared in ways that break
  them; a GPU context made before the fork does not work after it. Make those in
  `after_fork(context)`. Load onto the GPU there too: a model in GPU memory is not shared
  by forking.
- `init_context` must be a plain `def`: an `async` one would make its objects on an
  event loop that the workers do not have. `after_fork` may be `async`, and then runs on
  the loop that serves the worker; the handler may be either.
- `context.worker_id` is `"0"` in `init_context`, which runs once whatever the number of
  workers, and the worker's own number from `after_fork` on.
- Memory is shared until it is written. A model that is only read stays shared; Python
  objects that are touched are copied little by little, since reading one updates its
  reference count. Large buffers, tensors and arrays stay shared; a model made of
  millions of small Python objects shares less.
- Random numbers repeat across workers unless they are seeded in `after_fork`. A fork
  copies the state of a generator with everything else: Python's `random` seeds itself
  again in the copy, NumPy's global generator and those of most libraries do not. Two
  workers then draw the same numbers, and a worker that replaces another starts the
  sequence again. Seed in `after_fork`, as above.
- What the function registers to run at exit (`atexit`), at import or in
  `init_context`, runs once, in the process that loaded the function, when the gateway
  stops. It does not run in the workers: what it releases, a temporary directory for
  one, is shared by all of them, and the exit of one worker must not take it from the
  others. A worker runs at its exit what it registered in `after_fork` or later,
  and what libraries do at exit for what the worker made: a temporary directory it made
  is removed, a daemon process of `multiprocessing` it started is ended. A telemetry
  library that flushes at exit is therefore set up in `after_fork`, for each worker. A
  worker that stops has 5 s for all of it, as without `preload`.
- A process that the function starts with `multiprocessing`, or with `os.fork`, is
  ended by SIGTERM as any process is, and so by `Process.terminate()`: it does not get
  the way a worker handles that signal, which is to finish the call in flight first.
- A worker that ends is replaced, and what it was doing fails with 502, also when a
  process that the worker started lives on. Such processes are ended with the worker,
  unless they moved to a process group of their own.
- If the process that holds the function ends, its workers are ended with it and the
  gateway starts over: the function is loaded again. A worker that cannot be forked,
  for want of memory or of process ids, is asked for again after a while, and costs
  neither the workers that run nor the loaded function.
- The gateway needs a directory it can write to, for the socket on which it asks for
  workers: the one `TMPDIR` names, or `/tmp`. A pod whose root file system is read-only
  mounts an `emptyDir` there.
- `preload` does nothing for a job, which is one process: the gateway says so in a
  warning.

| Object | Members |
|---|---|
| `context` | `logger.{debug,info,warn,warning,error}` and their `*_with(msg, **fields)` forms, `Response`, `user_data`, `worker_id` (a string, `"0"` for the first worker), and what `init_context` sets |
| `event` | `id`, `trigger.{kind,name}`, `method`, `path`, `url`, `headers`, `fields` (a dictionary), `content_type`, `body`, `size`, `timestamp`, `get_header()` |
| `event.body` | `bytes`; `None` for a request without a body; the decoded value when the content type is exactly `application/json` and the body parses |
| return value | `str` → 200 `text/plain`; `dict` or `list` → 200 `application/json`; `(status, body)`; `context.Response(body, headers, content_type, status_code)`; `bytes` → 200 `text/plain`; a generator → a streamed response; an exception → 500 with the message and the traceback |

These rules are pinned by [test/behaviour](test/behaviour/README.md).

## Interfaces

- `job` - run the function once and exit
- `http` - arbitrary HTTP requests
- `openai` - the OpenAI APIs, in front of a server that speaks them
- `openinference` - Open Inference Protocol v2, REST and gRPC
- `extproc` - Envoy external processor
- `websocket` - WebSocket server
- `rtsp` - reads an RTSP stream: audio (linear PCM) or video (MJPEG, H.264)
- `mjpeg` - reads an MJPEG stream

`job` stands alone; the others can be combined in one gateway, in front of the same
function.

What an interface does depends on the workload. In front of a function (Python, or a
[worker](#workers) of another language), or a compiled model, the gateway speaks the
protocol itself and calls the workload with events: the sections below describe that.
In front of a `server` workload it relays the protocol; `http`, `openinference`,
`extproc` and `websocket` do either, `openai` only relays, and `job`, `rtsp` and `mjpeg`
need a function.

### Job

The gateway starts the function, calls the handler once and exits with the result: there
is no listener and no request.

```yaml
version: 1
workload: {kind: python, handler: "handler:handler"}
interfaces:
  - kind: job
    timeout: 1h                   # optional; the job is stopped and exits with 124 after it
    input: {"text": "hello"}      # optional; event.body of the one call. Or inputFile: <path>
```

A workload of kind `command` runs any command to completion in place of a Python handler
(`workload: {kind: command, command: ["/app/job", "--once"]}`).

| Exit code | Meaning |
|---|---|
| 0 | the handler returned |
| 1 | the handler raised, or returned a status outside 2xx |
| 2 | the import or `init_context` failed |
| 124 | the `timeout` of the job was exceeded |
| 125 | the configuration is invalid |
| 126 | the prepare step failed, or the workload could not be started |
| 128 + n | the workload was killed by signal n |

### HTTP

Every request, whatever its method and path, is one event; the answer of the handler is
the response.

```yaml
interfaces:
  - kind: http
    port: 8080                    # default 8080
    maxBodySize: 4Mi              # default 4Mi; a larger body is answered 413
```

Query parameters are in `event.fields`. A request that finds no free worker within
`queueTimeout` is answered 503. An error produced by the gateway itself, as opposed to
one the function returned, carries the header `X-DH-Gateway-Error` with `busy`,
`timeout`, `upstream`, `shutdown` or `too_large`.

```bash
curl http://localhost:8080/ -X POST -d 'hello'
```

### Extproc

The `extproc` interface handles the messages of Envoy's external processing filter. See
the [Envoy Proxy Specification](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/ext_proc_filter)
for the configuration of the filter.

The handler processes and transforms the incoming request, the outgoing response, or
decides that the exchange stops. The scenarios, selected by `type`:

- `preprocessor`: receives the event of the incoming HTTP message (URL, body, headers) and returns the modified message for the upstream service. A response with a status above 0 is sent to the client at once, and so is an error.
- `postprocessor`: receives the event of the outgoing HTTP message and returns the modified message for the client. A response with a status above 0 is sent with that status.
- `observeprocessor`: receives both messages and may process them without altering the flow. Its results are ignored.
- `wrapprocessor`: receives both messages and may change them. To keep a request from reaching the upstream service, it returns a `context.Response` with a status above 0.

The phase of the exchange is in the `processing-phase` header of the event:

- request headers: 1
- request body: 2
- response headers: 4
- response body: 5

Header values of an `extproc` event are `bytes`.

```yaml
interfaces:
  - kind: extproc
    type: wrapprocessor
    port: 5051
    gracefulShutdownTimeout: 15
    maxConcurrentStreams: 100
    processingOptions:
      logStream: false
      logPhases: false
      requestIdHeaderName: x-request-id
      bufferStreamedBodies: false
      perRequestBodyBufferBytes: 102400
      decompressBodies: true
```

- `type` the processing pattern (required)
- `port` the gRPC port (required)
- `gracefulShutdownTimeout` seconds the open streams are given at shutdown (15)
- `maxConcurrentStreams` of the gRPC server (100)
- `logStream`, `logPhases` log the processing, for debugging (false)
- `requestIdHeaderName` the request id header of the proxy (`x-request-id`)
- `bufferStreamedBodies` whether a streamed body is buffered, up to `perRequestBodyBufferBytes` (false, 0)
- `decompressBodies` whether a body is decompressed for the function (true)

`processingOptions`, when given, replace the defaults as a whole: an option that is left
out is off.

To try it, [test/extproc/envoy-compose](test/extproc/envoy-compose/docker-compose.yaml) has
an Envoy proxy with a [configuration](test/extproc/envoy-compose/envoy.yaml) that sends
all traffic to an external processor on the host (`host.docker.internal`, port 5051) and
a simple upstream service. [test/extproc/run.sh](test/extproc/run.sh) runs the processor:

```bash
curl localhost:8080/resource -X POST -H 'Content-type: text/plain' -d 'hello' -s -vvv
```

### WebSocket

Clients connect to `/ws` and send messages. At every `processing_interval` the function is
given what a client sent since the last time, and its answer goes back to that client as
one message: text when the body is UTF-8, binary otherwise.

```yaml
interfaces:
  - kind: websocket
    websocket_addr: ":9001"       # required
    processing_interval: 2000     # milliseconds; default 2000
    is_stream: false              # default false
    chunk_bytes: 160000           # stream mode; default 160000
    max_bytes: 1440000            # stream mode; default 1440000
    trim_bytes: 1120000           # stream mode; default 1120000
    max_clients: 4                # default: the calls the workload takes (workers × concurrency)
```

- Without `is_stream` each message stands for itself, and the function is given the
  latest one of the interval.
- With `is_stream` what a client sends is one stream of bytes, such as audio samples. The
  stream is taken in chunks of `chunk_bytes`; the function is given the latest window, of
  at most `max_bytes` (the oldest `trim_bytes` are dropped when it is over), whenever a
  new chunk arrived.
- Each client has its own window. `event.fields["connection"]` names the client.
- One client more than `max_clients` is answered 503. A client that answers no ping loses
  its place.

```python
def handler(context, event):
    return "ACK: " + event.body.decode("utf-8")
```

### RTSP

The gateway connects to an RTSP stream, as a client of the camera or media server, and at
every `processing_interval` gives the function what arrived: the latest window of audio,
or the video, as the latest frame in a JPEG or as the H.264 of the stream. What the
function returns goes to the sink.

```yaml
interfaces:
  - kind: rtsp
    rtsp_url: rtsp://camera.local:8554/stream   # required
    media_type: audio             # audio (default) or video
    video_output: jpeg            # video: jpeg (default) or h264
    processing_interval: 2000     # milliseconds; default 2000
    chunk_bytes: 16000            # audio; default 16000
    max_bytes: 1440000            # audio; default 1440000
    trim_bytes: 1120000           # audio; default 1120000
    sink: {kind: webhook, url: "http://consumer:9000/results"}
```

- Audio: linear PCM, given little-endian; the window works as in the stream mode of
  `websocket`. `event.fields` has `sample_rate`, `channels` and `bit_depth`.
- Video, `video_output: jpeg`: the latest frame, as `image/jpeg` with `width` and
  `height` in `event.fields`. A camera that sends MJPEG has its frames given as they
  came, in any build of the gateway. H.264 is decoded, which needs a gateway built with
  the `openh264` tag and the OpenH264 library; the published images do not have it (see
  [H.264 video and OpenH264](docs/openh264.md)). In them a camera that sends only H.264
  is not read: the gateway logs an error that says so and what to set, once, and looks
  at the stream again every minute. It stays ready, and the function is never called,
  so read the log of a video function that gets no frames. A stream that offers both is
  read as MJPEG.
- Video, `video_output: h264`: the H.264 of the stream, not decoded, in any build. Each
  event is `video/h264`, an Annex B stream from the latest key frame, with the SPS and
  PPS before it, up to the latest frame: it decodes on its own, and its last picture is
  the latest frame. `event.fields` has `frames`, how many it holds, `group`, a number
  that changes at every key frame, and `width` and `height` when the SPS gives them. An
  event is due when a frame arrived since the last one. Decode it in the function, for
  example with PyAV:

  ```python
  import av

  def handler(context, event):
      codec = av.CodecContext.create("h264", "r")
      frame = None
      for packet in codec.parse(event.body) + codec.parse(None):
          for frame in codec.decode(packet):
              pass
      for frame in codec.decode(None):
          pass
      image = frame.to_ndarray(format="rgb24")   # the latest frame
      ...
  ```

  This decodes every frame since the key frame again at each event: half a group of
  pictures on average. With a camera at 30 frames/s, a key frame every 2 s and
  `processing_interval: 100`, that is about 300 frames decoded each second to look at
  10. A function can keep its decoder instead and give it only what is new: while
  `group` is unchanged, an event is the one before it with frames added at its end.

  ```python
  import av

  decoder = {"group": None, "fed": 0, "codec": None}   # of this worker

  def handler(context, event):
      if event.fields["group"] != decoder["group"]:     # a key frame: start again
          decoder.update(group=event.fields["group"], fed=0, codec=av.CodecContext.create("h264", "r"))
      codec = decoder["codec"]
      new, decoder["fed"] = event.body[decoder["fed"]:], len(event.body)
      frame = None
      for packet in codec.parse(new) + codec.parse(None):
          for frame in codec.decode(packet):
              pass
      if frame is None:      # the decoder has no picture to give yet
          return             # no answer: nothing goes to the sink
      image = frame.to_ndarray(format="rgb24")   # the latest frame, without B-frames
      ...
  ```

  The function counts for itself what it has given its decoder, because an event may be
  replaced by a newer one before it reaches the function. Each worker process has its
  own decoder.

  A kept decoder gives the latest frame only on a stream without B-frames, which is
  what most cameras send. It is never flushed, as the first example flushes its own,
  because a flushed decoder takes no more input; and a decoder that is not flushed
  holds back the pictures it may still have to put in order. On a stream with B-frames
  it is therefore behind the latest frame by that many pictures (2 to 5 in a test with
  three B-frames in a row), and has none to give for the first events of a group.
  PyAV's `codec.has_b_frames` says, once frames were decoded, whether the decoder is
  reordering. A function that needs the latest frame of such a stream decodes each
  event on its own, as in the first example.

  Decoding is then the function's: the image that ships the decoder, here PyAV's wheel
  with FFmpeg, is the one that distributes it.
- H.264, decoded or not, needs a stream with periodic key frames (IDR frames). Nothing
  is given before the first key frame of a session, and a group holds at most 32 MiB:
  the frames past it wait for the next key frame. A stream that only refreshes gradually
  (intra refresh) has no key frame after its first: joined later it gives nothing, and
  joined at the start it stops once the group is full. The gateway logs a warning when
  it has waited 10 s for a key frame, and again every minute while it waits.
- A stream that ends, stalls or cannot be reached is connected to again after 5 s.

### MJPEG

The gateway connects to a Motion JPEG stream over HTTP, extracts its frames and gives them
to the function. Use cases: video analytics, surveillance, quality control, traffic or
retail analytics on camera feeds.

```yaml
interfaces:
  - kind: mjpeg
    url: "http://camera.example.com:8080/stream.mjpg"   # required
    processing_factor: 1          # give the function one frame in N; default 1
    idle_timeout: 30              # seconds without a frame before reconnecting; default 30, 0 for never
    sink: {kind: rtsp, port: 8554, path: /processed, type: video}
```

The event of a frame:

- **Body**: the JPEG image (bytes), content type `image/jpeg`
- **Fields**: `frame_num` (counted over all frames), `url`, `timestamp`

```python
import cv2
import numpy as np

def handler(context, event):
    image = cv2.imdecode(np.frombuffer(event.body, np.uint8), cv2.IMREAD_COLOR)
    gray = cv2.cvtColor(image, cv2.COLOR_BGR2GRAY)
    context.logger.info_with("frame", number=event.fields["frame_num"])
    _, encoded = cv2.imencode(".jpg", gray)
    return context.Response(body=encoded.tobytes(), content_type="image/jpeg", status_code=200)
```

### How live sources are processed

`rtsp`, `mjpeg` and `websocket` never make their source wait for the function:

- As many items are with the function at the same time as it takes calls
  (`workers × concurrency`); their answers reach the sink in the order of the items.
- An item that arrives while all workers are busy waits in a slot of one, and a newer
  item replaces it. A function that is slower than its camera is given the latest frame,
  not an old one; the replaced frames are counted in the metric `dh.events.dropped`.
- An answer goes to the sink when its status is below 400 and it has a body.
- The address of a stream is given without its password, in events, logs and telemetry.

### Sinks

`rtsp` and `mjpeg` take a `sink`, where the answers of the function go.

| Kind | What it does | Attributes (defaults) |
|---|---|---|
| `mjpeg` | serves each answer as a frame of an MJPEG stream | `port` (8081), `path` (`/stream`), `boundary` (`frame`) |
| `rtsp` | serves the answers over RTSP: JPEG frames as MJPEG video, or 16-bit little-endian PCM as audio | `port` (8554), `path` (`/stream`), `type` `video` or `audio` (`video`), `sample_rate` (16000), `channels` (1), `rtp_port` (8000; even; 0 for TCP only) |
| `websocket` | sends each answer as a message on a connection it opens, and reopens | `url` (required), `messageType` `binary` or `text` (`binary`), `timeout` seconds (10) |
| `webhook` | sends each answer as the body of an HTTP request | `url` (required), `method` (`POST`), `headers`, `timeout` seconds (10), `maxRetries` (3), `retryDelay` seconds (1) |

```bash
# with an rtsp sink on port 8554 and path /processed
ffplay rtsp://localhost:8554/processed
```

[test/](test/README.md) has a scenario for each combination: `test/mjpeg`,
`test/mjpeg-rtsp`, `test/mjpeg-webhook`, `test/mjpeg-websocket`, `test/rtsp_audio-webhook`,
`test/rtsp_video-webhook`, `test/websocket_discrete`, `test/websocket_stream`.

### OpenInference

The `openinference` interface serves a model with the
[Open Inference Protocol v2](https://github.com/kserve/open-inference-protocol),
over REST and gRPC, compatible with NVIDIA Triton, KServe and other clients of the
protocol.

#### REST endpoints

- `GET /v2/health/live` - server liveness
- `GET /v2/health/ready` - server readiness
- `GET /v2/models/{model_name}/versions/{version}/ready` - model readiness
- `GET /v2/models/{model_name}/versions/{version}` - model metadata (inputs and outputs)
- `POST /v2/models/{model_name}/versions/{version}/infer` - inference

The `/versions/{version}` part can be left out.

#### gRPC

The `GRPCInferenceService` of the protocol: `ServerLive`, `ServerReady`, `ModelReady`,
`ServerMetadata`, `ModelMetadata`, `ModelInfer`.

#### Configuration

```yaml
interfaces:
  - kind: openinference
    model_name: my-model              # default "model"
    model_version: "1.0"              # default "1"
    rest_port: 8080                   # default 8080
    grpc_port: 9000                   # default 9000
    enable_rest: true                 # default true
    enable_grpc: true                 # default true
    input_tensors:                    # what the metadata endpoints advertise
      - name: input
        datatype: FP32
        shape: [1, 3, 224, 224]
    output_tensors:
      - name: output
        datatype: FP32
        shape: [1, 1000]
```

**Model signature.** The tensors above are what the interface advertises on
`GET /v2/models/<name>` and `ModelMetadata`; they are not enforced on requests to a
function. A workload that knows the signature of its model supplies it instead: the
`tvm` workload reads `metadata.json` next to `model.so`, which is also how the
quantization parameters of an int8 model reach the client. Quantized tensors may declare
`scale`, `zero_point` and `quantized_dimension`, published under the v2 `parameters` map;
the gRPC `ModelMetadata` cannot carry them.

**Supported data types:**

`BOOL`, `UINT8`, `UINT16`, `UINT32`, `UINT64`, `INT8`, `INT16`, `INT32`, `INT64`, `FP16`, `BF16`, `FP32`, `FP64`, `BYTES`

Datatype names are upper-case. `FP16` and `BF16` have no typed field in the gRPC
`InferTensorContents`, so gRPC clients send them in `raw_input_contents` and receive them in
`raw_output_contents`.

**Tensor data in the handler:**

The handler always sees tensors in the REST (JSON) form, whichever protocol the client used:

- Requests are validated before the handler runs: the datatype must be supported, every element
  must fit it (e.g. `INT8` in -128..127), and the element count must match the shape.
- `data` from gRPC clients is a flat, row-major array, with floats written as floats. From
  REST clients it is passed as sent, flat or nested.
- Output `data` may be flat or nested (e.g. `ndarray.tolist()`), or a single value for a scalar;
  nesting must be regular. Each output needs a `datatype`. The `shape`, when given, must match
  the element count; when omitted, it is inferred. Outputs that do not fit their datatype or
  shape fail the request instead of reaching the client.
- Values that are not finite are the strings `"NaN"`, `"Infinity"` and `"-Infinity"` in the
  JSON form. The bare words Python's `json` writes for them in an answer are accepted too.
- numpy scalars and arrays are not JSON: answer `array.tolist()`.
- `BYTES` elements are strings: plain text when the bytes are valid UTF-8, otherwise base64,
  marked by the tensor parameter `"content_type": "base64"`. To return binary `BYTES`,
  base64 them and set that parameter on the output tensor. gRPC clients receive the decoded
  bytes; REST clients receive the strings and parameter as returned.
- A response with an error status (400 or above) is relayed as an error: over REST with the
  same status and the body `{"error": "<message>"}`; over gRPC with the matching status code.
  The message is the `error` field of a JSON body, or the body text.

Section 6.7.3 of the [design](docs/design/serverless-gateway.md) has the complete rules.

**Handler function:**

```python
import json

def handler(context, event):
    request = event.body                      # the inference request, decoded
    inputs = request["inputs"]

    # ... your model inference code ...

    return context.Response(
        body=json.dumps({
            "model_name": event.headers["X-Model-Name"],
            "model_version": event.headers["X-Model-Version"],
            "outputs": [
                {"name": "output", "datatype": "FP32", "shape": [1, 1000], "data": output_data}
            ]
        }),
        headers={},
        content_type="application/json",
        status_code=200
    )
```

#### Testing

[test/openinference/](test/openinference/README.md) has three example services and a pytest
suite that tests them over REST, gRPC and Triton's clients:

```bash
python -m pip install -r test/openinference/integration/requirements.txt
python -m pytest test/openinference/integration
```

```bash
# a single service by hand
./test/openinference/run.sh

curl http://localhost:8080/v2/health/live
curl http://localhost:8080/v2/models/test-model/versions/1.0
curl -X POST http://localhost:8080/v2/models/test-model/versions/1.0/infer \
  -H "Content-Type: application/json" \
  -d '{"inputs": [{"name": "input", "datatype": "FP32", "shape": [1, 3], "data": [1.0, 2.0, 3.0]}]}'
```

## Workers

A Python function is run by a worker: a process that takes events from the gateway and
answers them, over the [worker protocol](docs/spec/worker-protocol.md). A workload of
kind `worker` is any other process that speaks that protocol. It gets what a Python
function gets: every interface that builds events (`http`, `openinference`, `extproc`,
`websocket`, `rtsp`, `mjpeg`), the readiness gates, limits and deadlines, traces and
logs. There are two ways to run one.

```yaml
# started by the gateway, as the Python workers are
workload:
  kind: worker
  command: ["/app/worker", "--model", "/models/m"]   # finds its connection as file descriptor 3
  workers: 2                      # processes, each on a connection of its own
  restart: always                 # always (default) or never
  initTimeout: 2m
```

```yaml
# run by something else, typically another container of the pod
workload:
  kind: worker
  address: unix:///run/dh/worker.sock    # or tcp://127.0.0.1:7000
  initTimeout: 2m                 # how long the gateway waits for it at its start
```

- **How many calls at a time** is the worker's to say, when it is ready. For workers the
  gateway starts, `maxInFlight` defaults to what they announce together. An external
  worker may come back taking more, or fewer: the calls are held to what it takes now,
  and `maxInFlight` has no default.
- **Streams.** A worker that takes one event at a time writes a streamed answer as fast
  as its client reads it. One that takes several shares its connection among them: a
  stream whose client falls more than 8 MiB behind is cut, so that the other calls do
  not wait for it.
- **An external worker** listens, and the gateway connects to it: one connection, on
  which the calls in flight are told apart by their ids. The gateway may start first and
  waits, with what it waits for in `GET /ready`. When the worker goes away the gateway
  stays up: it reports not ready, fails the calls itself with 502, and connects again
  until the worker is back. It never stops a worker it did not start, so a gateway that
  restarts finds the function still loaded. The address is in the pod, a Unix socket or
  a loopback address, unless `allowRemote: true`: the protocol is neither authenticated
  nor encrypted.
- **A Python function in a container of its own** is the worker of this repository
  listening instead of being started:
  `python -m dhserverless.worker --handler handler:handler --listen unix:///run/dh/worker.sock`.
  It loads the function once, serves one gateway after another, and on SIGTERM finishes
  the event it is handling before it exits. The socket has the permissions the umask
  of the worker leaves: run the two containers as the same user, or give the worker
  `--socket-mode 660` and a group they share. On a TCP address, listen on the loopback:
  the worker warns when it does not.
- **Writing a worker.** The protocol is frames of a JSON header and a raw body over one
  socket; the specification has test vectors. [test/worker](test/worker/README.md) has a
  conformance suite to run against a worker, and a second implementation in Go,
  [sampleworker](test/worker/sampleworker/worker.go), a few hundred lines with the
  standard library.

## Servers behind the gateway

A workload of kind `server` is a process that already serves the protocol of the
interface: an HTTP service, an engine of the OpenAI APIs, a model server. The gateway
relays to it and adds what it adds to a function: the readiness gates and the health
endpoint, limits and deadlines, traces, metrics and the access log, a clean stop. It
never sends such a workload an event, so `job`, `rtsp` and `mjpeg` cannot be put in
front of one.

```yaml
version: 1
workload:
  kind: server
  # the process to start; without it the server is run by something else
  command: ["python3", "-m", "vllm.entrypoints.openai.api_server", "--model", "/shared/model",
            "--host", "127.0.0.1", "--port", "8001", "--served-model-name", "my-model"]
  http: http://127.0.0.1:8001     # where it serves HTTP; or unix:///run/server.sock
  grpc: 127.0.0.1:9001            # where it serves gRPC, if it does; or unix:///path
  readiness:
    httpGet: /health              # a path that must answer 2xx
    models: [my-model]            # names the server must list
    warmup:                       # one real request per start of the server
      path: /v1/chat/completions
      body: {model: my-model, messages: [{role: user, content: ping}], max_tokens: 1}
      timeout: 5m
    period: 1s                    # defaults: 1s, 1s, 3
    timeout: 1s
    failureThreshold: 3
  initTimeout: 0s                 # how long the server has to become ready; 0 for no limit
  restart: never                  # never (default) or always
  maxInFlight: 0                  # calls in flight; 0, the default, for no limit
  timeout: 0s                     # per call; 0 for none
interfaces:
  - {kind: openai, port: 8000}
```

**Managed or external.** With `command` the gateway starts the server as its child, in
the same container, with the environment of the gateway and of the `prepare` step: it
forwards the stop signal, and by default exits with the exit code of the server when the
server exits, so that the pod shows why (`restart: always` restarts it in place
instead). Without `command` the server is external, typically another container of the
pod: the gateway waits for it, and when it goes away reports not ready, fails the calls
itself with 502 until it is back, and stays up. [test/sidecar](test/sidecar) has that
pod and a test of it.

**Addresses.** The server is in the pod of the gateway: a loopback address or a Unix
socket. Any other address is refused unless `allowRemote: true`.

**Readiness.** The interfaces open their ports when the server has passed its checks,
so a client is refused a connection, and is never left waiting on a model that is still
loading. Without `readiness`, the check is the one of the protocol: a connection for
`http` and `websocket`, `GET /v1/models` for `openai`, `GET /v2/health/ready` (or the gRPC
`ServerReady`) for `openinference`, a gRPC connection for `extproc`. An engine that has no
`/v1/models` needs `httpGet` with a route of its own, or `tcp: true`. One that answers it
with 401 or 403, because it was given an API key, is taken for ready: the gateway has no
key to send. With `models`, `openai` asks `GET /v1/models` and wants every name listed,
which such an engine does not do without the key, and
`openinference` asks the readiness of each model. `grpc: true` asks over gRPC what is
asked over HTTP by default, and `tcp: true` asks for a connection only. The warm-up
request is the one check that says the model answers, for an engine that lists a model
before it has loaded it; it carries the header `X-DH-Warmup` and is sent again only
after the server restarted. `GET /ready` on port 8082 names the check that fails.

**What is relayed.** Everything, as it is: any method and path, the query as written,
headers, bodies of any size without holding them, chunked and streamed answers as they
are written (a token of a stream is not kept for the next), trailers, `Expect:
100-continue`, upgrades such as WebSocket, compressed bodies still compressed. The
gateway answers no path of the interface itself, health and metrics routes of the server
included. A request reaches the server with two differences: the peer the gateway saw is
added to `X-Forwarded-For`, and `traceparent` is that of the gateway's span when
telemetry is on. Clients speak HTTP/1.1 or HTTP/2 without TLS to the gateway, which
speaks HTTP/1.1 to the server, and HTTP/2 for gRPC requests. A client that goes away
cancels the request at the server. When the gateway stops, an upgraded connection such
as a WebSocket session is waited for like a request, until `drainTimeout`, and then cut. [test/conformance](test/conformance) runs the same
client against a server directly and through the gateway and compares what it sees.

**Errors.** An answer of the server is relayed whatever its status. An error the
gateway produces itself carries `X-DH-Gateway-Error` (a trailer of the same name over
gRPC): `upstream` with 502 when the server cannot be reached or ended the connection,
`timeout` with 504, `busy` and `shutdown` with 503, `too_large` with 413.

### HTTP

```yaml
workload: {kind: server, command: ["/app/server", "--port", "9090"], http: "http://127.0.0.1:9090"}
interfaces:
  - kind: http
    port: 8080
    maxBodySize: 100Mi            # optional; no limit by default. A larger body is answered 413
```

Any HTTP service. The operation of a call, in spans and logs, is its method; the path is
an attribute of the span, without the query.

### OpenAI

For a server of the OpenAI APIs: vLLM, SGLang, TEI, llama.cpp's server, Ollama, a
container of your own. Every request is relayed, whatever its path, so an endpoint that
the gateway does not know, new or specific to an engine, works as plain HTTP. For the
endpoints it knows, it reads what its telemetry needs from the bodies as they pass,
without holding or changing them.

```yaml
interfaces:
  - kind: openai
    port: 8000                    # default 8080
    observe: usage                # usage (default) or route
    provider: vllm                # optional: the name of the engine, in spans and metrics
    maxBodySize: 0                # no limit by default: prompts with images are large
```

| Endpoint (by the end of the path) | What is read |
|---|---|
| `/chat/completions`, `/completions`, `/responses` | the model, whether it streams, the token usage, why it ended, the id of the answer, the time to the first event of a stream |
| `/embeddings`, `/moderations`, `/rerank`, `/score`, `/pooling`, `/classify` | the model, the usage when there is one |
| `/audio/transcriptions`, `/audio/translations`, `/images/generations`, `/images/edits` | the model, also from a form |
| `/audio/speech` | the model, the time to the first byte |
| `/realtime` (WebSocket) | the duration of the session, the messages and their bytes in each direction |
| anything else | the method and the status, as on `http` |

- **Telemetry** follows the OpenTelemetry conventions for generative AI, version 1.41.0:
  span attributes `gen_ai.operation.name`, `gen_ai.request.model`, `gen_ai.response.model`,
  `gen_ai.response.id`, `gen_ai.response.finish_reasons`, `gen_ai.usage.input_tokens`,
  `gen_ai.usage.output_tokens`; metrics `gen_ai.server.request.duration`,
  `gen_ai.server.time_to_first_token`, `gen_ai.server.time_per_output_token` and
  `gen_ai.client.token.usage`. The metrics are labelled with the model the server names
  in its answer, never the one a client asked for. `provider` is the
  `gen_ai.provider.name` of both: the gateway cannot tell which engine it is in front
  of, so the attribute is left out unless the configuration names it.
- **Usage in streams.** A stream says how many tokens it used only when the client asks
  with `stream_options: {include_usage: true}`. The gateway does not add the option, so
  without it the token counts of a stream are not recorded; durations and the time to
  the first token always are.
- **What is not read.** A compressed answer is relayed and not decompressed: its model
  and usage are left out, and `dh.gateway.observe.skipped` counts it, as it counts a
  compressed request. `observe: route` reads no body at all.
- **Errors of the gateway** have the error body of the APIs,
  `{"error": {"message", "type", "code"}}` with a code such as `gateway_upstream`, so
  that the client libraries report them as they report an error of the server.
- **Credentials and content.** `Authorization` is relayed and never logged. Prompts and
  answers are in no log line, and in no span unless
  [content capture](#health-telemetry-and-logs) is turned on.

```bash
go run ./test/openai/mock -address 127.0.0.1:8001 -models my-model &   # a stand-in engine
DH_CONFIG=pkg/config/testdata/valid/openai-sidecar.yaml go run ./cmd/dhgateway run &
curl localhost:8000/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model": "my-model", "messages": [{"role": "user", "content": "hello"}]}'
```

### Open Inference

For a model server that speaks the protocol already. REST requests are relayed to
`workload.http` and gRPC calls to `workload.grpc`, frame by frame and without decoding:
tensors are not converted, health, metadata, reflection and the extensions of a server
reach it like inference does, and the limits on message sizes are the server's. The
gateway reads the name and the version of the model, from the path or from the first
fields of the message, for its spans.

```yaml
workload: {kind: server, command: ["mlserver", "start", "/shared/model"], http: "http://127.0.0.1:8085", grpc: "127.0.0.1:8086"}
interfaces:
  - kind: openinference
    rest_port: 8080
    grpc_port: 9000
    enable_rest: true             # needs workload.http
    enable_grpc: true             # needs workload.grpc, or translate
    translate: false              # serve gRPC in front of a server that has REST only
    validate: false               # check the tensors of a request before relaying it
```

- `translate: true` serves the gRPC port for a workload that has the REST API only: each
  call becomes the REST request that means the same, with the conversion of tensors the
  gateway uses for functions. A `BYTES` tensor that is not text, such as an image,
  cannot be written in JSON: it is sent as bytes after the JSON, with the binary data
  extension of the protocol, which Triton and KServe implement. A server without the
  extension, such as MLServer, refuses such a request.
- `validate: true` refuses a request whose tensors do not fit their shape and datatype,
  with 400 or `INVALID_ARGUMENT`, before the server sees it. It reads the whole request,
  where a relay otherwise holds nothing, up to 512 MiB. What it cannot read is relayed
  unchecked: tensors sent as binary data after the JSON, a compressed request, and
  tensors in shared memory. It is a help against mistakes, not a guard.
- `model_name`, `model_version` and the tensor definitions do not apply: they are the
  server's.

### Extproc

For a process that is an external processor of Envoy already: Envoy is pointed at the
gateway, and the gateway relays each stream to `workload.grpc`, message by message and
without decoding. The gRPC health service, which Envoy can ask of its cluster, and
reflection reach the processor like the streams do.

```yaml
workload: {kind: server, command: ["/app/processor", "--port", "9001"], grpc: "127.0.0.1:9001"}
interfaces:
  - kind: extproc
    port: 5051
    maxConcurrentStreams: 100     # optional: streams open on one connection of Envoy
    gracefulShutdownTimeout: 15   # optional, seconds: a shorter wait than drainTimeout at a stop
```

- Each stream, which is one HTTP request that Envoy handles, is one call: one span, with
  the number of messages in each direction (`dh.extproc.messages.received`, `.sent`),
  how many of each phase Envoy asked about (`dh.extproc.phase.request_headers`, …), and
  `dh.extproc.immediate_response` when the processor answered the request itself. The
  counter `dh.extproc.messages` has the same by direction and phase. The gateway reads
  which phase a message is of, from its first bytes, and nothing of the headers and
  bodies it carries.
- `type` and `processingOptions` are those of the processor the gateway runs for a
  function: in front of a server they do not apply, and are refused.
- [test/extproc/passthrough](test/extproc/passthrough/run.sh) runs a real Envoy against
  a processor directly and through the gateway, and compares what the client gets.

### WebSocket

For a process that is a WebSocket server already. A connection is relayed as the bytes
it is made of, on any path: the handshake is between the client and the server, with the
subprotocol and the extensions they agree on (compression included), and so are pings
and the closing handshake with its status and reason. A request that asks for no upgrade
is relayed like any HTTP request.

```yaml
workload: {kind: server, command: ["python3", "server.py"], http: "http://127.0.0.1:9090", maxInFlight: 64}
interfaces:
  - {kind: websocket, websocket_addr: ":9001"}
```

- A connection is one call for as long as it is open: one span, and a place among the
  calls in flight. `workload.maxInFlight` is therefore the number of clients connected at
  the same time; one more is answered 503 with `busy`. At a stop, open connections are
  waited for until `drainTimeout` and then cut.
- The gateway reads the head of each frame as it passes, to count: the span has
  `dh.websocket.messages.received` and `.sent`, `dh.websocket.bytes.received` and
  `.sent` (payload bytes as they are on the wire, so compressed when the two ends
  compress), and `dh.websocket.close_code` when the connection ended with a closing
  handshake. The counters `dh.websocket.messages` and `dh.websocket.message.bytes` grow
  while a session lasts. A realtime session of the `openai` interface is counted the
  same way.
- `chunk_bytes`, `max_bytes`, `trim_bytes`, `processing_interval` and `is_stream` shape
  the events of a function, and `max_clients` bounds its clients: in front of a server
  they do not apply, and are refused.
- [test/websocket_passthrough](test/websocket_passthrough/run.sh) puts the gateway in
  front of a server written with the `websockets` package and compares a client's view
  of both.

## Health, telemetry and logs

- **Health**, on port 8082: `GET /ready`, `GET /live` and `GET /startup` answer with the
  readiness gates of the gateway, naming the one that is pending (the prepare step, the
  start of the workers, `init_context`, the checks and the warm-up request of a server,
  the interfaces).
- **Telemetry**: OpenTelemetry, configured only through the standard `OTEL_*` variables,
  and off when no exporter is configured. One server span for each call, with the trace
  context of the client honoured and passed on to the function; metrics for the durations
  of HTTP and gRPC calls, rejections, dropped media frames, and the life of the workload:
  whether it is ready, how long each readiness gate took, restarts, calls given up. The
  requests of `http` are named by their method, since any path may come, and by the
  template of `routes` they match, as in `GET /items/{id}`. Templates have the syntax of
  Go's `net/http`: `{path...}` for the rest of a path, `/{$}` for the root alone. They
  route nothing. `metrics.prometheus: true` adds a scrape endpoint,
  `GET /metrics`, on the health port.
- **Content capture**, off by default: `OTEL_TRACING_CONTENT=true` puts the beginning
  of the body of each request and of each answer on the span of its call, as
  `dh.request.body` and `dh.response.body`, for every interface and workload.
  `OTEL_TRACING_CONTENT_MAX_BYTES` is how much of each, 8Ki by default, at most 1Mi; a
  body that was cut has `dh.request.body.truncated`. A body that is not text is not
  kept: one that is compressed, a file upload, an image or audio frame, the messages of
  a gRPC call. Its size is recorded (`dh.request.body.size`) and why it was left out
  (`dh.request.body.omitted`: `compressed` or `binary`). Headers are never captured, so
  credentials stay out of the traces. The bodies hold what users send and are answered,
  prompts and personal data among it: the gateway logs a warning at start when this is
  on, and it is for whoever turns it on to see that the trace backend may hold them.
  Nothing is captured when no exporter of traces is configured. Raise the limit with
  the collector in mind: at 1Mi a batch of spans can pass what a collector accepts in
  one request, 4 MiB by default over gRPC, and the whole batch is then lost.
- **Logs**: JSON lines on standard output, from the gateway and from `context.logger`,
  with `trace_id` and `span_id` where there is a trace.
- **Memory**: the gateway asks its own runtime to stay within half of the memory limit of
  its container, or nine tenths when the workload is in another container. It is a soft
  limit, for the gateway alone; set `GOMEMLIMIT` for another value.
- **Stop**: on SIGTERM the gateway stops accepting work, lets the calls in flight finish
  within `drainTimeout`, stops the workers and exits.

## Images

| Image | Built from | Content |
|---|---|---|
| `digitalhub-serverless` (layer) | [Dockerfile.layer](Dockerfile.layer), target `layer` (the default) | `/opt/dh`: the gateway as a static binary, `uv` and the Python worker. `FROM scratch`: it is mounted as a volume into another image, or run as a sidecar. For the runtimes that do not need the DigitalHub SDK |
| `digitalhub-serverless-sdk` (layer with the SDK) | [Dockerfile.layer](Dockerfile.layer), target `layer-sdk` | the same `/opt/dh`, with the wheels of the DigitalHub SDK and runtimes. It is mounted into an image that has Python of the same version |
| `python-runtime` (full) | [Dockerfile.handler](Dockerfile.handler) | Python, the DigitalHub SDK and runtimes installed, and the same `/opt/dh` |
| `tvm-runtime-go` | [images/tvm](images/tvm/RELEASE.md) | the gateway with the TVM runtime, for compiled models; see the [TVM runtime guide](pkg/workload/tvm/README.md) |

```bash
make layer-image layer-sdk-image handler-image PYTHON_VERSION=3.12 SERVERLESS_LABEL=dev
```

The layer is the same for every Python version. The layer with the SDK and the full image
are built for one (`--build-arg PYTHON_VERSION`, 3.10 to 3.14 in the release workflows).

A published release, pre-releases included, pushes each image under the tag of that release
alone. There is no `latest` tag: name the release.

| Image | Tag |
|---|---|
| `digitalhub-serverless` | `<release>` |
| `digitalhub-serverless-sdk` | `<python>-<release>` |
| `python-runtime` | `<python>-<release>` |

The full image takes `--build-arg WITH_OPENH264=true` for H.264
video over RTSP given as JPEG frames; it is off in the published images, which give
MJPEG over RTSP, and H.264 undecoded with `video_output: h264`, without it, and
[docs/openh264.md](docs/openh264.md) says why and what to check before publishing an image
built with it.

To run the full image, mount the function into the home directory, where the workers
start, and its configuration (`RELEASE` is the release to run):

```bash
docker run --rm -p 8080:8080 -p 8082:8082 \
  -v "$PWD/handler.py:/home/nonroot/handler.py:ro" \
  -v "$PWD/dh-gateway.yaml:/etc/dh/dh-gateway.yaml:ro" \
  ghcr.io/scc-digitalhub/digitalhub-serverless/python-runtime:3.12-$RELEASE
```

## Development

See CONTRIBUTING for contribution instructions.

```bash
make dhgateway            # the static binary, in .bin/
make test                 # Go tests, the tests of the Python worker, the handler API, the worker protocol
make test-gateway-cgo     # the builds that need native libraries: TVM and H.264
make test-openai          # the openai interface with the official Python client
make bench                # benchmarks
```

| Where | What |
|---|---|
| [cmd/dhgateway](cmd/dhgateway) | the command, and its end-to-end tests |
| [pkg/iface](pkg/iface), [pkg/sink](pkg/sink) | the interfaces and the sinks |
| [pkg/workload](pkg/workload), [pkg/pipeline](pkg/pipeline) | the pool of workers (Python, or any other of the worker protocol), the server and TVM workloads; what is applied to every call |
| [pkg/iface/relay](pkg/iface/relay) | the HTTP and gRPC relays of the interfaces in front of a server |
| [py/dhserverless](py/dhserverless) | the Python worker |
| [docs/design/serverless-gateway.md](docs/design/serverless-gateway.md), [docs/spec/worker-protocol.md](docs/spec/worker-protocol.md) | the design, and the protocol between gateway and worker |
| [docs/design/serverless-gateway-plan.md](docs/design/serverless-gateway-plan.md) | the implementation plan, its status, what changed from the earlier processor, known gaps |
| [test/](test/README.md) | scenarios, the behaviour, conformance, worker conformance, openai and openinference suites, the sidecar test, benchmarks, the cgo image |

The gateway replaced a processor built on Nuclio. Functions written for it keep their
`handler(context, event)` and `init_context`; what changed for a deployment is listed in
section 3 of the [plan and status](docs/design/serverless-gateway-plan.md) document.

## Security Policy

The current release is the supported version. Security fixes are released together with all other fixes in each new release.

If you discover a security vulnerability in this project, please do not open a public issue.

Instead, report it privately by emailing us at digitalhub@fbk.eu. Include as much detail as possible to help us understand and address the issue quickly and responsibly.

## Contributing

To report a bug or request a feature, please first check the existing issues to avoid duplicates. If none exist, open a new issue with a clear title and a detailed description, including any steps to reproduce if it's a bug.

To contribute code, start by forking the repository. Clone your fork locally and create a new branch for your changes. Make sure your commits follow the [Conventional Commits v1.0](https://www.conventionalcommits.org/en/v1.0.0/) specification to keep history readable and consistent.

Once your changes are ready, push your branch to your fork and open a pull request against the main branch. Be sure to include a summary of what you changed and why. If your pull request addresses an issue, mention it in the description (e.g., “Closes #123”).

Please note that new contributors may be asked to sign a Contributor License Agreement (CLA) before their pull requests can be merged. This helps us ensure compliance with open source licensing standards.

We appreciate contributions and help in improving the project!

## Authors

This project is developed and maintained by **DSLab – Fondazione Bruno Kessler**, with contributions from the open source community. A complete list of contributors is available in the project’s commit history and pull requests.

For questions or inquiries, please contact: [digitalhub@fbk.eu](mailto:digitalhub@fbk.eu)

## Copyright and license

Copyright © 2025 DSLab – Fondazione Bruno Kessler and individual contributors.

This project is licensed under the Apache License, Version 2.0.
You may not use this file except in compliance with the License. Ownership of contributions remains with the original authors and is governed by the terms of the Apache 2.0 License, including the requirement to grant a license to the project.
