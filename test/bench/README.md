<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Benchmarks

`bench` measures the serverless gateway on one machine with the scenarios of the
[design](../../docs/design/serverless-gateway.md), section 8. The same command measured
the Nuclio-based processor the gateway replaced, on the same machine; those results are
kept in `results/` as the baseline, and the tables below compare the two. The processor
is no longer in this repository (its last commit is `c5132a0`), so its figures cannot be
taken again from this tree. Where a table says "today's processor", it is that one.

There are two families of scenarios:

- **Function scenarios** run a Python function under the gateway.
- **Pass-through scenarios** put the target in front of a mock server that is part of
  this command and has a fixed, known timing. With `-target direct` there is nothing in
  between, which is the reference; with `-target gateway` the gateway is, in front of
  the mock as an external `server` workload, and the difference is its overhead. With
  `-target proxy` a plain reverse proxy is in between ([plainproxy](plainproxy/main.go),
  the one of the Go standard library in a process of its own): the control that tells
  what part of the overhead any proxy has.

## Run

From the repository root:

    go run ./test/bench                       # every scenario, the gateway
    go run ./test/bench -target direct        # pass-through scenarios, no gateway
    go run ./test/bench -target proxy         # those over plain HTTP, a plain proxy
    go run ./test/bench -scenario http-echo-1k,job-noop

It builds the gateway without cgo, with symbols stripped. The functions run with the
interpreter the harness finds (`DH_TEST_PYTHON`, else `venv/bin/python` of the
repository, else `python3`); the media scenarios need Pillow in it:

    venv/bin/pip install pillow

Results are printed as a table and written to `results/<label>.json`; the default label
is `<target>-<os>-<arch>`.

| Flag | Default | Meaning |
|---|---|---|
| `-target` | `gateway` | `gateway`, `direct` or `proxy` |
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
| `http-async-io-c32` | the same, each worker handling 32 calls at the same time | the same |
| `openinference-rest` | an FP32 1×3×224×224 tensor as JSON to a handler that answers 1000 scores; 2 workers, 8 connections | the same |
| `openinference-grpc` | the same tensor as raw bytes over gRPC | the same |
| `mjpeg-720p30` | a 1280×720 MJPEG stream at 30 frames/s; the handler decodes and re-encodes each frame; results to a webhook sink | frames processed per second, frames the source had to skip, CPU per frame |
| `rtsp-audio` | live 16 kHz mono PCM over RTSP; every 200 ms the handler gets the last 2 s of audio; results to a webhook sink | windows processed per second, CPU per window |
| `rtsp-video` | the synthetic H.264 video, 1280×720 at 30 frames/s, over RTSP; every 100 ms the handler gets the latest frame as a JPEG, decodes it and reads its frame index; results to a webhook sink | frames processed per second, CPU per frame, age of a frame when its result arrives |
| `job-noop` | a job whose handler does nothing | wall time from start to exit |
| `idle-rss` | idle service, 2 workers, each holding `-model-mb` allocated in `init_context` | resident memory of the target and its workers |
| `idle-rss-preload` | the same with `preload: true`: the memory is allocated once, in the process the workers are forked from | the same; on Linux also the memory with shared pages counted once |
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
installed. The command builds that variant itself for this scenario. No released image
decodes H.264: the decoder is opt-in at build time
([docs/openh264.md](../../docs/openh264.md)). This scenario measures a capability of the
code, which the full image of the gateway gets with `--build-arg WITH_OPENH264=true`.

## Pass-through scenarios

| Scenario | What it does | Measures |
|---|---|---|
| `pt-http-echo-1k`, `pt-http-echo-1m` | POST to a server that returns the body; 8 connections | requests/s, latency percentiles |
| `pt-http-stream` | 50 server-sent events, the first after 20 ms, then one every 10 ms; 8 streams | time to first event, the part of it in transit, time between events |
| `openai-chat-stream-1`, `openai-chat-stream-200` | streamed chat completions of 100 tokens, the first after 50 ms, then one every 20 ms; 1 and 200 concurrent streams | time to first token, the part of it in transit, time between tokens |
| `openai-chat-image-5m` | a chat completion whose prompt carries a 5 MB inline image; 4 connections | requests/s, latency percentiles |
| `openai-chat-image-5m-route` | the same with `observe: route`: the gateway does not read the bodies. Gateway only; the difference from the scenario above is what reading costs | requests/s, latency percentiles, CPU |
| `pt-openinference-rest`, `pt-openinference-grpc` | FP32 1×3×224×224 to a model server that answers 1000 scores without inference, as JSON over REST (0.9 MB) and as raw bytes over gRPC (0.6 MB); 8 connections | requests/s, latency percentiles |
| `extproc-phases` | one ext_proc stream per exchange with four phases, each answered before the next; 8 connections | exchanges/s, latency of the four phases together |
| `pt-websocket-echo` | 8 WebSocket connections that stay open to a server that returns each message; one 1 KB message and its answer | messages/s, latency of a message and its answer |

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
  to the first event and the spread of the time between events. Compare the first event
  by its time *in transit*: the time to the first event without the time the server held
  it, which the server says in a header. The timer of the server fires up to a
  millisecond late, by an amount that differs between runs by more than the gateway adds.
- A stream that waits for its first event finds every process on the way idle, and
  waking each takes time that a busy connection does not show. Compare the gateway with
  `-target proxy` there, over several rounds that alternate the targets: single rounds
  differ by several tenths of a millisecond.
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
| layer image (`Dockerfile.layer`, linux/arm64) | 303 MB, 237 MB compressed | 252 MB, 222 MB compressed |
| full image (`Dockerfile.handler`, linux/arm64) | 2 264 MB, 883 MB compressed | 1 567 MB, 658 MB compressed |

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

## The gateway after phase 5: pass-through

[results/phase5-direct-darwin-arm64.json](results/phase5-direct-darwin-arm64.json) and
[results/phase5-gateway-darwin-arm64.json](results/phase5-gateway-darwin-arm64.json),
taken one after the other on the reference laptop: the mock server reached directly, and
through the gateway with the mock as an external `server` workload. Client, gateway and
server share the machine.

| Scenario | Direct | Through the gateway | Added |
|---|---|---|---|
| `pt-http-echo-1k` | 70 912 req/s, p50 0.10 ms, p99 0.33 ms | 34 537 req/s, p50 0.21 ms, p99 0.53 ms, 0.13 CPU ms/req | p50 +0.11 ms |
| `pt-http-echo-1m` | 3 465 req/s, p50 2.26 ms, p99 3.41 ms | 1 830 req/s, p50 4.27 ms, p99 6.01 ms, 1.19 CPU ms/req | p50 +2.0 ms |
| `pt-http-stream` | first event p50 21.20 ms, p99 22.70 ms; gap p50 9.99 ms, p99 11.20 ms | first event p50 21.78 ms, p99 23.09 ms; gap p50 9.98 ms, p99 11.31 ms | first event +0.58 ms; gap none |
| `openai-chat-stream-1` | first token p50 51.30 ms, p99 51.48 ms; gap p50 19.99 ms, p99 21.06 ms | first token p50 51.86 ms, p99 57.99 ms; gap p50 19.98 ms, p99 21.08 ms | first token +0.56 ms; gap none |
| `openai-chat-stream-200` | first token p50 50.78 ms, p99 87.67 ms; gap p50 20.00 ms, p99 21.14 ms | first token p50 50.59 ms, p99 66.57 ms; gap p50 20.00 ms, p99 20.28 ms, 3.4 CPU ms per stream | none that shows |
| `openai-chat-image-5m` | 602 req/s, p50 6.62 ms, p99 7.67 ms | 576 req/s, p50 6.89 ms, p99 8.26 ms, 1.88 CPU ms/req | p50 +0.27 ms |
| `openai-chat-image-5m-route` | – | 581 req/s, p50 6.85 ms, p99 8.00 ms, 1.73 CPU ms/req | reading the bodies: 0.14 CPU ms/req |
| `pt-openinference-rest` | 7 251 req/s, p50 1.08 ms, p99 1.72 ms | 3 986 req/s, p50 2.02 ms, p99 2.72 ms, 0.88 CPU ms/req | p50 +0.94 ms |
| `pt-openinference-grpc` | 7 430 req/s, p50 1.08 ms, p99 1.53 ms | 4 498 req/s, p50 1.72 ms, p99 2.89 ms, 0.61 CPU ms/req | p50 +0.64 ms |

Against the budget of the design (section 8):

- **Added latency of a small request: within it.** 0.11 ms at the median for 1 KB, where
  the budget is 0.3 ms.
- **Streams: the tokens are not delayed, the first one is by more than the budget.** The
  time between events is the same to a hundredth of a millisecond, at one stream and at
  200. The first event of a stream comes 0.56 ms later at the median when streams are
  opened one at a time, against a budget of 0.3 ms; under 200 concurrent streams no
  delay shows. The request of a stream that is alone finds every hop idle, and pays for
  waking each one.
- **Throughput: not within it, as the budget was written.** "At most 5% below direct"
  holds where the server does some work: 4% with the 5 MB prompt. It cannot hold against
  a server that does none. In a closed loop the throughput is the number of connections
  over the latency, so a hop that takes as long as the server halves it: 71 000 to
  35 000 requests/s at 1 KB. What the gateway costs there is 0.13 ms of CPU for each
  request, which bounds what one gateway relays at about 7 500 requests/s for each core
  it is given.
- **Large bodies are carried, not held.** Relaying 1 MB costs the gateway 1.2 ms of CPU,
  which is the copy in and out of two more sockets. Its memory does not follow: its
  resident size stayed between 22 and 28 MiB while it relayed three uploads of 512 MiB
  and a 64 MiB prompt that it scanned (measured by hand with `ps`, not by this command).
- **Reading the bodies costs 8% of the CPU of the gateway** on a 5 MB prompt (1.88
  against 1.73 ms), and nothing that shows in the latency. The scanner skips a string
  without reading it byte by byte, and an image is one string.
- **Tensors.** 0.9 MB of JSON costs 0.9 ms more over REST, and 0.6 MB of raw bytes
  0.6 ms more over gRPC, where the frames are relayed without being decoded. For
  comparison, the same tensor to a Python function through the event path takes 50 ms
  over REST and 37 ms over gRPC (phase 2), most of it Python decoding the numbers.

The first runs of these scenarios through the gateway failed a few requests in the echo
scenarios (3 in 350 000 at 1 KB, 32 in 15 000 at 1 MB), and none directly. The mock
answered while it still read the request, which an HTTP/1.1 server of Go does only when
told to; and the relay had the same limit on its own side. Both were corrected, the
relay with a test of its own, and the figures above are from after.

`extproc-phases` was measured directly only at this phase: the relay of `ext_proc` came
with phase 6, and its figures are in the next section.

## The gateway after phase 7: everything again

[results/phase7-gateway-darwin-arm64.json](results/phase7-gateway-darwin-arm64.json) and
[results/phase7-direct-darwin-arm64.json](results/phase7-direct-darwin-arm64.json): every
scenario, run again on the reference laptop when the plan was complete, against the
baselines of the first section. No function scenario moved from the phase that first
measured it by more than runs differ. Two pass-through figures are higher than in phase
5, and are noted under their table. The images were not built and measured again.

Functions, against the processor the gateway replaced:

| Scenario | Processor (baseline) | Gateway, phase 7 |
|---|---|---|
| `http-echo-1k` | 17 303 req/s, p50 0.45 ms, 0.165 CPU ms/req | 25 446 req/s, p50 0.29 ms, 0.143 CPU ms/req |
| `http-echo-1m` | 179 req/s, p50 44.3 ms, 13.7 CPU ms/req | 588 req/s, p50 13.1 ms, 5.7 CPU ms/req |
| `http-json-1k` | 16 837 req/s, p50 0.47 ms, 0.164 CPU ms/req | 24 646 req/s, p50 0.31 ms, 0.146 CPU ms/req |
| `http-async-io` | 19.6 req/s, p50 3 258 ms | 19.8 req/s, p50 3 247 ms |
| `http-async-io-c32` | no such setting | 627 req/s, p50 102 ms, 0.161 CPU ms/req |
| `openinference-rest` | 159 req/s, p50 50.1 ms, 57.7 CPU ms/req | 148 req/s, p50 53.1 ms, 57.1 CPU ms/req |
| `openinference-grpc` | 201 req/s, p50 39.9 ms, 15.8 CPU ms/req | 198 req/s, p50 40.2 ms, 17.1 CPU ms/req |
| `mjpeg-720p30` | 30.1 of 30 frames/s, 20.6 CPU ms per frame | 30.0 of 30 frames/s, 17.8 CPU ms per frame |
| `rtsp-audio` | 5.0 of 5 windows/s, 3.4 CPU ms per window | 5.0 of 5 windows/s, 2.8 CPU ms per window |
| `rtsp-video` | 10.1 of 10 frames/s, 31.7 CPU ms per frame, frame age 33 ms | 10.0 of 10 frames/s, 25.6 CPU ms per frame, frame age 33 ms |
| `job-noop` | 16.2 s | 0.10 s |
| `idle-rss` | 1 096 MB in 3 processes | 1 068 MB in 3 processes |
| `idle-rss-preload` | no such setting | 554 MB in 4 processes |
| `binary-size` | 70.8 MB | 25.3 MB |

- The two `openinference` scenarios are the ones whose time is Python decoding a tensor
  from JSON, on either side: they are equal within the variation between runs (the
  gateway measured 160 and 214 requests/s in phase 2, on a machine that had been awake
  longer).
- **`preload` halves the memory of two workers that hold a model.** The model is in the
  process the workers are forked from, and in each worker without being copied. macOS
  counts a page that processes share once, so the resident sizes add up to what is
  held. Linux counts it in every process: there the same run reads 1 578 MB of resident
  memory in 4 processes with `preload`, against 1 065 MB in 3 without, and the memory
  with shared pages counted once, which is what a container is charged, is 549 MB
  against 1 057 MB (golang:1.27 container, Python 3.13, `-model-mb 500`).

Pass-through, against the server reached directly:

| Scenario | Direct | Through the gateway | Added |
|---|---|---|---|
| `pt-http-echo-1k` | 72 766 req/s, p50 0.10 ms, p99 0.32 ms | 34 898 req/s, p50 0.21 ms, p99 0.53 ms, 0.13 CPU ms/req | p50 +0.11 ms |
| `pt-http-echo-1m` | 3 525 req/s, p50 2.22 ms, p99 3.42 ms | 1 821 req/s, p50 4.31 ms, p99 5.96 ms, 1.19 CPU ms/req | p50 +2.1 ms |
| `pt-http-stream` | first event p50 21.90 ms; gap p50 9.99 ms, p99 12.12 ms | first event p50 22.70 ms; gap p50 9.98 ms, p99 12.29 ms | first event +0.80 ms; gap none |
| `openai-chat-stream-1` | first token p50 52.33 ms; gap p50 20.00 ms, p99 21.92 ms | first token p50 52.84 ms; gap p50 20.00 ms, p99 21.95 ms | first token +0.51 ms; gap none |
| `openai-chat-stream-200` | first token p50 50.81 ms, p99 89.81 ms; gap p50 20.00 ms | first token p50 51.56 ms, p99 103.47 ms; gap p50 20.00 ms | first token +0.75 ms; gap none |
| `openai-chat-image-5m` | 596 req/s, p50 6.63 ms, p99 8.00 ms | 546 req/s, p50 7.24 ms, p99 8.92 ms, 1.90 CPU ms/req | p50 +0.61 ms |
| `openai-chat-image-5m-route` | – | 548 req/s, p50 7.23 ms, 1.81 CPU ms/req | reading the bodies: 0.10 CPU ms/req |
| `pt-openinference-rest` | 7 745 req/s, p50 1.01 ms, p99 1.78 ms | 4 268 req/s, p50 1.87 ms, p99 2.73 ms, 0.74 CPU ms/req | p50 +0.86 ms |
| `pt-openinference-grpc` | 6 946 req/s, p50 1.15 ms, p99 1.59 ms | 4 778 req/s, p50 1.66 ms, p99 2.66 ms, 0.58 CPU ms/req | p50 +0.51 ms |
| `extproc-phases` | 28 094 exchanges/s, p50 0.26 ms, p99 0.65 ms | 12 479 exchanges/s, p50 0.60 ms, p99 1.07 ms, 0.23 CPU ms/exchange | p50 +0.34 ms for four phases |
| `pt-websocket-echo` | 89 070 messages/s, p50 0.09 ms, p99 0.18 ms | 51 176 messages/s, p50 0.15 ms, p99 0.26 ms, 0.06 CPU ms/message | p50 +0.06 ms |

- The two stream paths of phase 6 are new here. An `ext_proc` exchange is a stream that
  is opened, four messages each way, and closed: the gateway adds 0.34 ms to the four
  phases together, which is what Envoy would wait longer for one request, and 0.23 ms
  of CPU. A WebSocket message and its answer on a connection that is open cost 0.06 ms
  more and 0.06 ms of CPU, with the heads of the frames read to count them.
- The 5 MB prompt and the first event of a stream measured higher than in phase 5
  (+0.61 against +0.27 ms, +0.80 against +0.58 ms), with the direct figures unchanged.
  The relay of bodies and of streams was not changed between the two phases. Both were
  looked into afterwards: see the two sections that follow.
- The last two rows were taken a few minutes after the others, in the same session, and
  added to the files.

## The first event of a stream

After phase 7 the delay of the first event was looked into, and the benchmark was given
the time in transit and the `proxy` target. Six rounds of 5 s (9 s for
`openai-chat-stream-1`), the three targets in an order that changed every round, on the
reference laptop: [direct](results/first-event-direct-darwin-arm64.json),
[proxy](results/first-event-proxy-darwin-arm64.json) and
[gateway](results/first-event-gateway-darwin-arm64.json). Each file has the scenarios of
all six rounds, one after the other. The figures are the median of the six p50; the
difference is the mean over the rounds, with its standard error.

| Scenario | Direct | Plain proxy | Gateway | Gateway over plain proxy |
|---|---|---|---|---|
| `pt-http-stream`, first event in transit | 0.36 ms | 0.76 ms | 0.96 ms | +0.18 ± 0.10 ms |
| `openai-chat-stream-1`, first token in transit | 0.44 ms | 0.75 ms | 0.94 ms | +0.18 ± 0.16 ms |
| `openai-chat-stream-200`, first token in transit | 2.0 ms | 2.0 ms | 2.6 ms | +0.12 ± 0.42 ms |
| `pt-http-echo-1k`, p50 | 0.10 ms | 0.34 ms | 0.21 ms | −0.13 ms |

- **Most of the delay is that of any proxy.** Of the 0.63 ms the gateway adds to the
  first event of an HTTP stream, a plain proxy adds 0.45 ms. The gateway is within the
  0.2 ms over it that the design allows, on average: the rounds spread as much as the
  figure, so a run of fewer does not decide it.
- **It is the cost of waking up.** In a separate probe, not part of this command, a
  process that only copies bytes between two sockets added 0.31 ms. With four threads
  spinning, so that the processor did not go idle, the gateway added 0.15 ms in place
  of 0.63.
- **Telemetry** (OTLP over HTTP, every request traced) added 0.09 ± 0.04 ms to the
  first event in that probe, and nothing measurable with the processor awake.
- On busy connections the gateway is faster than the plain proxy. The likely reason is
  that the proxy allocates a buffer for each body, where the gateway reuses them; it was
  not tested. The proxy is a control for the streams, not a target to match.

## The throughput of a 5 MB prompt

`openai-chat-image-5m` was then measured in eight rounds of 5 s, with the targets in an
order that changed every round, and the direct connection twice in each round to see
what two equal runs differ by: [direct](results/image-5m-direct-darwin-arm64.json) (the
first eight entries are the first run of each round, the last eight the second),
[proxy](results/image-5m-proxy-darwin-arm64.json) and
[gateway](results/image-5m-gateway-darwin-arm64.json). Mean over the rounds, with its
standard error:

| | Throughput |
|---|---|
| Direct | 598 req/s, p50 6.60 ms |
| Plain proxy | 566 req/s, p50 6.93 ms |
| Gateway | 563 req/s, p50 6.95 ms |
| Gateway against direct | −5.9 ± 1.4% |
| Plain proxy against direct | −5.3 ± 1.1% |
| Gateway against plain proxy | −0.6 ± 1.3% |
| Second direct run against the first | −2.3 ± 0.7% |

- **The loss is that of any proxy.** The gateway is within the 3% below the plain proxy
  that the design allows. A limit much tighter than that could not be checked: the
  standard error of eight rounds is 1.3%.
- **The older limit, 5% below direct, could not be decided here.** Two equal runs differ
  by almost half of it.
- **Nothing in the relay of the body stands out.** In a separate probe, not part of this
  command, which changed target every second, a process that only copies bytes was
  3.4 ± 0.4% below direct, the plain proxy 3.3 ± 0.7% and the gateway 3.0 ± 0.4%. Not
  reading the bodies (`observe: route`) and copying them in pieces of 256 KB in place of
  32 KB made no difference to the throughput.
- **What a hop costs against direct depends on how the server reads.** The mock server
  parses the prompt while it arrives, which hides most of the time the body takes. In
  the same probe, a server that read the whole body and then waited 5 ms lost 19 ± 3%
  behind the gateway, 18 ± 5% behind the process that copies bytes and 22 ± 2% behind
  the plain proxy.

## Not covered

- TVM: the runtime needs its native libraries and a cgo build. This covers
  `openinference` with TVM in-process and with the Rust runtime behind pass-through,
  the two deployments that decision D8 of the design names. The pass-through
  scenarios measure the relay in front of a mock model server instead.
- Pull time of the images: it depends on the network and the registry, and measuring it
  means removing the image from the local store. The compressed size, which is what a
  pull transfers, is measured instead.
