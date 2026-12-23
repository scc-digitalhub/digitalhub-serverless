<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Benchmarks

`bench` measures one serverless implementation on one machine with the scenarios of the
[design](../../docs/design/serverless-gateway.md), section 10. The same command
measures today's processor now and the gateway later, so the two can be compared on the
same machine.

There are two families of scenarios:

- **Function scenarios** run a Python function under the target (`processor` today,
  `gateway` from phase 1).
- **Pass-through scenarios** put the target in front of a mock server that is part of
  this command and has a fixed, known timing. With `-target direct` there is nothing in
  between, which is the reference; with `-target gateway` (from phase 5) the difference
  is the overhead of the gateway. Today's processor cannot do this.

## Run

From the repository root:

    go run ./test/bench                       # function scenarios, today's processor
    go run ./test/bench -target direct        # pass-through scenarios, no gateway
    go run ./test/bench -scenario http-echo-1k,job-noop
    go run ./test/bench -target gateway       # from phase 1

It builds the target without cgo, with symbols stripped. The function scenarios need the
Python environment described in [test/behaviour](../behaviour/README.md), plus Pillow for
the MJPEG scenario:

    venv/bin/pip install pillow

Results are printed as a table and written to `results/<label>.json`; the default label
is `<target>-<os>-<arch>`.

| Flag | Default | Meaning |
|---|---|---|
| `-target` | `processor` | `processor`, `gateway` or `direct` |
| `-scenario` | all | comma-separated names; scenarios that do not apply to the target are skipped |
| `-duration` | `10s` | measured time of each load scenario |
| `-warmup` | `2s` | load applied before measuring |
| `-log-level` | `info` | log level of the target |
| `-model-mb` | `500` | memory held by each worker in `idle-rss` |
| `-job-runs` | `3` | runs of `job-noop` |
| `-layer-image`, `-handler-image` | | local image references; each adds an `image-size-*` scenario |
| `-label`, `-out` | | name and file of the result |

## Function scenarios

| Scenario | What it does | Measures |
|---|---|---|
| `http-echo-1k` | POST 1 KB, the handler returns the body as bytes; 2 workers, 8 connections | requests/s, latency percentiles, CPU per request |
| `http-echo-1m` | the same with 1 MB | the same |
| `http-json-1k` | POST 1 KB of JSON, decoded for the handler and returned in a JSON object | the same |
| `http-async-io` | `async def` handler awaiting 100 ms; 2 workers, 64 connections | the same |
| `http-async-io-c32` | the same, each worker handling 32 calls at the same time; gateway only, today's processor has no such setting | the same |
| `openinference-rest` | an FP32 1×3×224×224 tensor as JSON to a handler that answers 1000 scores; 2 workers, 8 connections | the same |
| `openinference-grpc` | the same tensor as raw bytes over gRPC | the same |
| `mjpeg-720p30` | a 1280×720 MJPEG stream at 30 frames/s; the handler decodes and re-encodes each frame; results to a webhook sink | frames processed per second, frames the source had to skip, CPU per frame |
| `rtsp-audio` | live 16 kHz mono PCM over RTSP; every 200 ms the handler gets the last 2 s of audio; results to a webhook sink | windows processed per second, CPU per window |
| `rtsp-video` | the synthetic H.264 video, 1280×720 at 30 frames/s, over RTSP; every 100 ms the handler gets the latest frame as a JPEG, decodes it and reads its frame index; results to a webhook sink | frames processed per second, CPU per frame, age of a frame when its result arrives |
| `job-noop` | a job whose handler does nothing | wall time from start to exit |
| `idle-rss` | idle service, 2 workers, each holding `-model-mb` allocated in `init_context` | resident memory of the target and its workers |
| `binary-size` | | size of the stripped executable |
| `image-size-layer`, `image-size-handler` | a local container image, given by flag | size on disk, gzip-compressed size of its export, layers |

The media sources are part of the command: an HTTP server that sends pre-encoded JPEG
frames on schedule and skips a frame when the reader is not keeping up, as a camera does,
and an RTSP server that sends a tone, or plays the synthetic video in a loop, in real
time.

### The synthetic video

`rtsp-video` plays [media/synthetic-720p30.h264](media/synthetic-720p30.h264): 150 frames
(5 seconds) of a generated scene, shapes moving over a drifting background, encoded as
H.264 constrained baseline with one key frame per second and no B-frames, 1.2 MB. Every
frame carries its index as a bar code in the top-left corner: two rows of sixteen 40-pixel
squares, the index in the first row and its complement in the second. The handler reads
it from the JPEG it receives, which proves the frame went through the decoder intact and
lets the benchmark tell how old the frame is.

The file is made by `genvideo`, which needs `ffmpeg` with libx264:

    go run ./test/bench/genvideo                          # the default video
    go run ./test/bench/genvideo -images 'photos/*.jpg'   # your own images as the scene
    go run ./test/bench/genvideo -seconds 10 -bitrate 4M -out /tmp/video.h264

With `-images` each picture is shown for one second, scaled to cover the frame, under the
same moving shapes and bar code. `-video` selects the file the scenario plays.

Decoding H.264 needs a target built with cgo, the `openh264` build tag and libopenh264
installed. The command builds that variant itself for this scenario, leaving the TVM
runtime out so that TVM's headers are not needed. No released image decodes H.264,
today's or the gateway's: the decoder is opt-in at build time
([docs/openh264.md](../../docs/openh264.md)). This scenario measures a capability of the
code, which the full image of the gateway gets with `--build-arg WITH_OPENH264=true`.

## Pass-through scenarios

| Scenario | What it does | Measures |
|---|---|---|
| `pt-http-echo-1k`, `pt-http-echo-1m` | POST to a server that returns the body; 8 connections | requests/s, latency percentiles |
| `pt-http-stream` | 50 server-sent events, the first after 20 ms, then one every 10 ms; 8 streams | time to first event, time between events |
| `openai-chat-stream-1`, `openai-chat-stream-200` | streamed chat completions of 100 tokens, the first after 50 ms, then one every 20 ms; 1 and 200 concurrent streams | time to first token, time between tokens |
| `openai-chat-image-5m` | a chat completion whose prompt carries a 5 MB inline image; 4 connections | requests/s, latency percentiles |
| `extproc-phases` | one ext_proc stream per exchange with four phases, each answered before the next; 8 connections | exchanges/s, latency of the four phases together |

With a gateway in front, CPU per request is also reported: it is the CPU time of the
gateway only, since the mock server and the client are this command.

## Method

Load is a closed loop: each connection sends its next request when the previous one is
answered. A request counts when its answer arrives inside the measured window. CPU per
request is the CPU time of the target and its workers during the window divided by the
requests answered in it; the load generator is not counted but runs on the same machine.

## Reading the results

- Results from different machines, or from a machine doing other work, are not
  comparable. Compare two targets only from runs on the same machine, one after the other.
- `http-async-io` is bound by the handler: with one request in flight per process, two
  workers answer about 20 requests per second whatever the client does.
- The media scenarios are bound by the source: the best result is "all offered items
  processed", and the figure to compare is the CPU per item. For `rtsp-video` that CPU
  includes decoding all 30 frames per second, not only the 10 given to the handler, and
  the frame age has the resolution of one frame, 33 ms.
- The stream scenarios are bound by the mock server: the figures to compare are the time
  to the first event and the spread of the time between events.
- CPU time comes from `/proc` on Linux and from `ps` elsewhere; `ps` has a resolution of
  10 ms per process.

## Baselines

Both were taken on the same 14-core Apple-silicon laptop. They are useful for comparing
the gateway on that laptop, not as a statement about production hardware.

[results/baseline-processor-darwin-arm64.json](results/baseline-processor-darwin-arm64.json):
today's processor, with the Python packages of the released image, Python 3.10.

| Scenario | Result |
|---|---|
| `http-echo-1k` | 17 303 req/s, p50 0.45 ms, p99 0.68 ms, 0.165 CPU ms/req |
| `http-echo-1m` | 179 req/s, p50 44.3 ms, p99 51.9 ms, 13.7 CPU ms/req |
| `http-json-1k` | 16 837 req/s, p50 0.47 ms, p99 0.71 ms, 0.164 CPU ms/req |
| `http-async-io` | 19.6 req/s, p50 3 258 ms |
| `openinference-rest` | 159 req/s, p50 50.1 ms, p99 60.8 ms, 57.7 CPU ms/req |
| `openinference-grpc` | 201 req/s, p50 39.9 ms, p99 43.7 ms, 15.8 CPU ms/req |
| `mjpeg-720p30` | 30.1 of 30 frames/s processed, none skipped, 20.6 CPU ms per frame |
| `rtsp-audio` | 5.0 of 5 windows/s processed, 3.4 CPU ms per window |
| `rtsp-video` | 10.1 of 10 frames/s processed, 31.7 CPU ms per frame, frame age p50 and p99 33 ms |
| `job-noop` | 16.2 s |
| `idle-rss` | 1 096 MB in 3 processes |
| `binary-size` | 70.8 MB |

[results/baseline-direct-darwin-arm64.json](results/baseline-direct-darwin-arm64.json):
the pass-through references, client connected straight to the mock server.

| Scenario | Result |
|---|---|
| `pt-http-echo-1k` | 71 546 req/s, p50 0.10 ms, p99 0.31 ms |
| `pt-http-echo-1m` | 2 849 req/s, p50 2.75 ms, p99 4.08 ms |
| `pt-http-stream` | first event p50 21.3 ms, p99 22.4 ms (sent at 20 ms); gap p50 9.99 ms, p99 11.8 ms (sent every 10 ms) |
| `openai-chat-stream-1` | first token p50 51.1 ms, p99 51.3 ms (sent at 50 ms); gap p50 20.0 ms, p99 21.0 ms (sent every 20 ms) |
| `openai-chat-stream-200` | first token p50 50.8 ms, p99 123 ms; gap p50 20.0 ms, p99 22.7 ms |
| `openai-chat-image-5m` | 551 req/s, p50 7.24 ms, p99 8.46 ms |
| `extproc-phases` | 29 445 exchanges/s, p50 0.25 ms, p99 0.67 ms |

[results/baseline-processor-images-linux-arm64.json](results/baseline-processor-images-linux-arm64.json):
the images of the committed tree, built locally for linux/arm64 with the Dockerfiles of
this repository.

| Image | On disk | Compressed | Layers |
|---|---|---|---|
| layer (`Dockerfile.layer`) | 303 MB | 237 MB | 7 |
| handler (`Dockerfile.handler`) | 2 264 MB | 883 MB | 18 |

Most of both is the Python wheels of the DigitalHub SDK and runtimes; the processor
binary is about 60 MB of it.

## The gateway after phase 1

[results/phase1-gateway-darwin-arm64.json](results/phase1-gateway-darwin-arm64.json):
`go run ./test/bench -target gateway` for the scenarios the gateway implements so far,
on the same laptop as the baselines.

| Scenario | Today's processor | Gateway |
|---|---|---|
| `http-echo-1k` | 17 303 req/s, p50 0.45 ms, 0.165 CPU ms/req | 26 209 req/s, p50 0.28 ms, 0.143 CPU ms/req |
| `http-echo-1m` | 179 req/s, p50 44.3 ms, 13.7 CPU ms/req | 534 req/s, p50 14.8 ms, 6.1 CPU ms/req |
| `http-json-1k` | 16 837 req/s, p50 0.47 ms, 0.164 CPU ms/req | 25 056 req/s, p50 0.30 ms, 0.147 CPU ms/req |
| `http-async-io` | 19.6 req/s, p50 3 258 ms | 19.8 req/s, p50 3 243 ms |
| `http-async-io-c32` | no such setting | 627 req/s, p50 102 ms, 0.175 CPU ms/req |
| `job-noop` | 16.2 s | 0.10 s |
| `idle-rss` | 1 096 MB in 3 processes | 1 064 MB in 3 processes |
| `binary-size` | 70.8 MB | 18.3 MB |
| layer image (`Dockerfile.gateway-layer`, linux/arm64) | 303 MB, 237 MB compressed | 252 MB, 222 MB compressed |
| full image (`Dockerfile.gateway-handler`, linux/arm64) | 2 264 MB, 883 MB compressed | 1 567 MB, 658 MB compressed |

`http-async-io` does not change because both run one request at a time per process.
`http-async-io-c32` sets the gateway's `concurrency` to 32, which lets an async handler
overlap its requests: the 64 connections of the client are then the limit.

## The gateway after phase 2

[results/phase2-gateway-darwin-arm64.json](results/phase2-gateway-darwin-arm64.json): the
gateway now serves `openinference`, so its two scenarios run against it. The others are
within the noise of the phase 1 run.

| Scenario | Today's processor | Gateway |
|---|---|---|
| `openinference-rest` | 159 req/s, p50 50.1 ms, 57.7 CPU ms/req | 160 req/s, p50 49.7 ms, 57.1 CPU ms/req |
| `openinference-grpc` | 201 req/s, p50 39.9 ms, 15.8 CPU ms/req | 214 req/s, p50 37.2 ms, 16.0 CPU ms/req |
| `binary-size` | 70.8 MB | 22.7 MB |

Both scenarios hand the tensor to the Python handler as JSON, as today, and most of
their time is Python decoding 150 000 numbers. The binary grew by 4.4 MB with the two
new interfaces, which bring in gRPC, protobuf and the Envoy API types.

The cost of the interface alone, without a function, is measured by the benchmarks of
its package: `go test -run xxx -bench ToFunction ./pkg/iface/openinference/` (about 28 ms
of the REST request above and 4.5 ms of the gRPC one are validation and conversion).
Run these scenarios on a machine that has been awake for a while: right after a wake
from sleep the same code measured half the throughput.

## The gateway after phase 3

[results/phase3-gateway-darwin-arm64.json](results/phase3-gateway-darwin-arm64.json): the
gateway now reads MJPEG and RTSP, so the three media scenarios run against it. Today's
processor was measured again in the same session
([results/phase3-processor-darwin-arm64.json](results/phase3-processor-darwin-arm64.json)).

| Scenario | Today's processor | Gateway |
|---|---|---|
| `mjpeg-720p30` | 30.1 of 30 frames/s, none skipped, 20.5 CPU ms per frame | 30.1 of 30 frames/s, none skipped, 18.0 CPU ms per frame |
| `rtsp-audio` | 5.0 of 5 windows/s, 6.4 CPU ms per window | 5.0 of 5 windows/s, 5.8 CPU ms per window |
| `rtsp-video` | 10.1 of 10 frames/s, 30.2 CPU ms per frame, frame age p50 and p99 33 ms | 10.0 of 10 frames/s, 28.5 CPU ms per frame, frame age p50 and p99 33 ms |
| `binary-size` | 70.8 MB | 24.7 MB |

Both targets process everything their source offers, and nothing is dropped: the source
skips no frame, and every frame it sends comes out at the sink. That is by construction,
since these scenarios never give the function more than it can do. The CPU for each item
is what there is to compare. `rtsp-audio` has only 50 windows in its ten seconds, which is at the
resolution of the CPU measurement on macOS: runs of either target have given between 2.6
and 6.4 ms. The binary grew by 2 MB with the RTSP and WebSocket
libraries. The file holds the function scenarios; the pass-through ones do not apply to
the gateway before phase 5.

These scenarios do not overload the function, and so they do not show what changed most:
a function that is slower than its source is now given the latest frame, where today's
processor makes the camera wait and falls behind. That is covered by a test,
`TestASlowFunctionIsGivenTheLatestFrame` in `cmd/dhgateway`, not by a benchmark.

## Not covered

- TVM: the runtime needs its native libraries and a cgo build. This covers
  `openinference` with TVM in-process and with the Rust runtime behind pass-through.
- Pull time of the images: it depends on the network and the registry, and measuring it
  means removing the image from the local store. The compressed size, which is what a
  pull transfers, is measured instead.
