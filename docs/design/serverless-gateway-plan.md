<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Serverless gateway: implementation plan and status

This document has the plan, the status and the history of the work. How the gateway is
built, and why, is in the [design](serverless-gateway.md); how to use it is in the
[README](../../README.md). The `W` and `D` numbers used here are the weak points and the
decisions of the design (its sections 7.2 and 9); W15 and D7 concern the work and not the
design, and are in section 6 here.

## 1. Status

| | |
|---|---|
| Implemented | Phases 0 to 8. The gateway has replaced the Nuclio-based processor in this repository, relays to servers that already speak a protocol (`http`, `openai`, `openinference`, `extproc`, `websocket`), runs workers that are not Python or not its own, and can fork the workers of a Python function from one process that loaded it. |
| Not done | Nothing has been run under Core. The boxes left open in section 4 say what is missing, phase by phase. |
| Elsewhere | Core's runners, launcher script and handler templates have to follow the new contract: section 3.1 here, and [core-adoption.md](core-adoption.md) for containers and model servers. |
| Known gaps | None. What section 7.2 listed as planned and missing is implemented. |

## 2. The processor that was replaced

As it was before the work: "today" in this section is the Nuclio-based processor. Its code
is no longer in this repository. The last commit that has it is `c5132a0`, and the files
named here are to be read there.

### 2.1 What it used from Nuclio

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

### 2.2 Inefficiencies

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

## 3. Changes from the processor

### 3.1 Overview, with what Core has to change

| Area | The processor | Gateway | Core change |
|---|---|---|---|
| Binary | `/opt/nuclio/processor --config … --platform-config …` | `<root>/bin/dhgateway run --config …` as the container command | container command, mount path |
| Layer | `/opt/nuclio/{processor, uv/, whl/, requirements/nuclio.txt, requirements/common.txt, py files}` | section 4.1 of the design; no worker requirements | requirements list passed to the launcher |
| Launcher | `entrypoint.sh` installs requirements, then starts the processor | the gateway starts first and runs the script as `workload.prepare` | script no longer starts the gateway; exports its environment through `DH_PREPARE_ENV` |
| Config | `function.yaml`, Nuclio schema (`spec.runtime`, `spec.handler`, `spec.triggers.<name>.attributes`), separate platform config | one file, section 6.9 of the design | new builder and spec classes replacing the Nuclio ones |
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
| Media interfaces (`rtsp`, `mjpeg`) | the reader waits for the function; one item at a time | latest-item buffer; `workers` items at a time, answers in order; an RTSP session is opened again (design, section 6.7.4) | – |
| WebSocket | one window for all clients; answers to the last client connected; as many clients as workers of the trigger | a window and answers for each client; `max_clients`, by default the calls the workload takes | optional `max_clients` |
| Sinks | `sink: {kind, attributes: {…}}` | attributes next to `kind`; the fixes of section 3.2 | builder |
| URL of a stream in events and logs | as configured | without its password | – |
| OpenAI-compatible servers | outside the processor | `openai` interface | optional adoption in model-serving runtimes |
| Non-Python workloads | the framework's own runtimes | worker protocol, pass-through, command | optional adoption |

### 3.2 Triggers and sinks

"Today" below is the processor.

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

### 3.3 Tensors and handler results

- Floats are written to a function as floats (the processor wrote `2` for `2.0`).
- The bare words `NaN`, `Infinity` and `-Infinity` that Python's `json` writes are read in
  an answer (the processor answered 500).
- The nesting of JSON tensor data must be regular (the processor checked only the count).
- An unknown REST path of `openinference` answers the JSON error of the protocol.
- A returned `list` is sent as JSON. The processor sent the first element as text, an
  accident of the batching in its wrapper.
- A job fails only on a status outside 2xx. The processor failed it on any status other
  than 200.

## 4. Implementation record

"Today" in this section is the processor, or the code before the phase that is described.
Section numbers are those of the design unless the text says otherwise.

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
- [x] Benchmark baseline (section 8): `test/bench`, results in `test/bench/results/`.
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
The HTTP scenarios are where phase 1 left them. TVM has no scenario (section 8).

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
      the scenarios showed what section 3.2 of this document lists as fixed (the time of RTSP packets,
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
- [ ] Release together with the Core version that emits the new contract (section 3 of this document),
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
- [x] Conformance suites and overhead benchmarks (section 8):
      [test/conformance](../../test/conformance/README.md) for HTTP through the three
      interfaces and for gRPC, [test/openai](../../test/openai/README.md) with the
      official Python client, and the pass-through scenarios of
      [test/bench](../../test/bench/README.md). The suites found three defects of the
      relay, which are fixed and pinned: request trailers were lost, a gRPC status
      without a message could arrive as a stream without a status, and an answer that
      began before its request had ended lost the rest of the request. The benchmarks
      say which parts of the budget of section 8 hold; see there.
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

A route template for the `http` interface was left out of this phase, and added later
(section 7.2). `gen_ai.provider.name` and content capture were added after the phase, as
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

- `rpc.server.duration` of section 6.10 was not recorded in this phase; it was added
  later (section 7.2).
- An external worker was run next to the gateway as a process, not in two containers:
  the sidecar test of phase 5 has a server in that place, not a worker.
- No benchmark of the two new stream paths at this phase; phase 7 has them. The reader
  of WebSocket frames is on only for `websocket` and `openai`; the `http` interface
  relays upgrades without it.
- A worker of a third language. The suite and the sample worker are what such a worker
  is written against.

#### Corrections made after the reviews of phase 6

The design states the result; this is the record of what was found and changed.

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

Against the acceptance of section 8:

| Acceptance | Result |
|---|---|
| `job` no-op at least 5 s shorter, under 1 s on the reference laptop | 0.10 s against 16.2 s |
| 1 MB `http` Python response: p50 and CPU lower than the processor | 13.1 ms and 5.7 ms of CPU, against 44.3 ms and 13.7 ms |
| `tvm` raw gRPC: CPU lower than the processor | not measured: there is no TVM scenario (the runtime needs its native libraries) |
| No regression on any functional test; the conformance suites show no difference | they pass, on macOS and on Linux, there in a container with and without an init process |

Not done in this phase:

- The opt-in `abandonTimeout` of weak point W18, which would recycle a process whose
  plain handler ignores a cancellation: it was not in the plan of this phase. It was
  added later (section 7.2).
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

## 5. Measured results

The runner, the baselines and the full results are in
[test/bench](../../test/bench/README.md), all recorded on one reference laptop. The
results of each phase are in section 4. This section has what the acceptance criteria of
the design (section 8) ask for.

The runner and the baselines recorded on the reference laptop are in
[test/bench](../../test/bench/README.md). Two figures from them set the expectations:
small HTTP requests are already cheap in the processor (0.16 ms of CPU per 1 KB request), while
payload-heavy paths are not (13 ms of CPU per 1 MB echo; 59 ms per image-sized tensor over
REST and 16 ms over gRPC, with a handler that does no inference).

The no-op job took 16.1 s in the baseline that set the target of under 1 s, and takes
0.10 s with the gateway. The binary was to be at most half the size of the processor's.

Pass-through, measured in phase 5 with client, gateway and server on one machine:

- Added p50 latency for 1 KB HTTP: 0.11 ms. Within the budget.
- Time between the events of a stream: unchanged, at one stream and at 200. The first
  event comes 0.56 ms later at the median when streams are opened one at a time, and
  shows no delay under 200 concurrent streams. That was over the budget of the time,
  0.3 ms against a direct connection. Most of it is the cost of waking an idle process,
  which any proxy has, so the budget is now 0.2 ms over a plain reverse proxy. Measured
  so, after phase 7, the gateway adds 0.18 ms (standard error 0.10) to an HTTP stream
  and 0.18 ms (0.16) to a chat completion: within the budget on average, with a spread
  between rounds as large as the figure.
- Throughput: 4% below direct with a 5 MB prompt, where the server does some work. Half
  of direct against a server that does none, since a hop that takes as long as the
  server halves a closed loop: there the cost of the gateway is stated in CPU, 0.13 ms
  for a small request. The budget was 5% below direct. Measured again after phase 7 the
  gateway was 5.9% below (standard error 1.4) and a plain reverse proxy 5.3% (1.1),
  while two direct runs differed by 2.3%. The budget is now 3% below the plain proxy,
  and the gateway is within it: 0.6% below (1.3).
- Memory of the gateway: between 22 and 28 MiB while relaying uploads of 512 MiB.
  Independent of the size of the payload.
- Reading the bodies of a 5 MB prompt: 0.14 ms of CPU, 8% of what the gateway spends on
  the request.
- Unary gRPC of 1 KB was not measured on its own. With a 0.6 MB tensor the relay adds
  0.64 ms at the median.
- The binary is 25.1 MB, against 70.8 MB.

## 6. Rollout

- **Scope and schedule (W15).** The generalization could have delayed the replacement of
  the processor. Phases 0 to 4 therefore delivered the replacement with the processor's
  features only, and pass-through came after, on core types and a pipeline fixed in phase 0.
- **Coordinated release (W16, W19).** There is no compatibility with the old
  configuration and paths: a new image does not run under an old Core, nor the reverse.
  Core selects the image and the layer version in its own configuration, so the switch is
  made in one Core release, and old images keep working with old Core versions.
  `dhgateway validate` and Core's end-to-end tests gate it.
- **User code that imports `nuclio_sdk` (D2).** The release notes give the one-line fix:
  import from `dhserverless`, or add `nuclio-sdk` to the function's requirements. Core's
  `guardrail-handler.py` imports it at module level, the other templates only under
  `TYPE_CHECKING`; all are to be switched.
- **`nuclio-sdk` in the images.** `digitalhub-runtime-python` 0.16.2b1 still declares it as
  a dependency, so it is present wherever the SDK is installed, the full image included.
  It goes away when the SDK drops it; nothing should rely on it.
- **`start_execution()` (D4).** Core's serve template calls it on worker 0 only. This is
  delivered with Core's alignment.
- **Order of adoption of `openai` (D7).** vLLM first; SGLang, TEI and Ollama follow once
  it is stable. KubeAI stays outside, and the deprecated HuggingFace runtime is left as it
  is.
- **What Core's sources were read at.** The integration profile of the design (section
  6.7.2) was checked against `runtime-model-serve` and `runtime-kubeai` on `main` at commit
  `e56c923` (2026-12-23). The endpoint paths and health routes of the engines are to be
  confirmed against the versions Core pins.

Core end-to-end runs still to be made on a cluster: `python+job`, `python+serve` (full
image, and layer on a custom base image), `openinference+serve`, `guardrail+serve`, `hydra`
job and subtask, `tvm+serve`.

## 7. Open points and known gaps

### 7.1 Decisions to look at again

- **D6**, token usage of `openai` streams whose client does not ask for it: once real usage
  shows how often counts are missing.
- **D8**, in-process TVM as the default: the comparison with the Rust runtime behind
  pass-through has not been measured, on any target.

### 7.2 Planned parts that were missing

Found when the design was compared with the code on 2026-12-28, and implemented the same
day. The design states them.

| Planned | How it was done |
|---|---|
| Metrics `rpc.server.duration`, `dh.workload.restarts`, `dh.workload.ready`, `dh.workload.startup.duration` | as named. `rpc.server.duration` is in milliseconds, as its convention has it |
| `http.server.*` metrics for every HTTP call | also on the REST side of `openinference` in front of a function or a TVM model. The three places that record them share `pkg/iface/serving` |
| `extproc` servers held to a gRPC connection, `openai` servers to `GET /v1/models`, by default | done. **This changes what an existing configuration does**: an `openai` server without `/v1/models` and without `readiness` was ready and is not any more. It sets `httpGet` or `tcp`. One that answers 401 or 403, for want of an API key, is ready; with `readiness.models` it is not |
| `abandonTimeout`, and a metric of abandoned calls (W18) | `workload.abandonTimeout`, off by default, and `dh.workload.abandoned`. The calls of the worker that are still waited for are not cut, and keep it out of use for a bounded time only |
| A configured route template for the spans of `http` | `routes` of the `http` interface, with `http.route` on spans and metrics |
| `GOMEMLIMIT` set by the gateway (W7) | a soft limit set from the memory limit of the container; the variable overrides it |
| Messaging conventions on the spans of media interfaces | done. **The spans have new names**: `process <interface>` in place of `frame`, `window`, `segment` and `message`, which are now in `dh.media.item` |
| Unix sockets created with mode 0600 (W14) | the socket of `preload` |
