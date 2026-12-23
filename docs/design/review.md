# Review: phase 3 of the serverless gateway

Reviewed on 2026-12-23 against [serverless-gateway.md](serverless-gateway.md), section 6.7.4
and the phase 3 checklist of section 9.

| Commit | Subject |
|---|---|
| `7e708bc` | Phase 3: websocket, rtsp, mjpeg, sinks |
| `ba7a5ca` | tvm and video for docker Image build fixes |

## Summary

The two commits implement phase 3 as the design describes it. No correctness defect was
found on the main paths. The findings below are about robustness and telemetry. Only
finding 1 is new; findings 2 to 6 were already in the Nuclio trigger and sink code and
came across with the port.

Findings 1 and 2 should be fixed before phase 3 is closed: they decide how a media
deployment looks in telemetry and whether it recovers by itself. Phase 3 already makes
an RTSP session that ends open again, and a stalled MJPEG stream is the same failure. Findings 3 and
4 were there before, but the new defaults and several interfaces per gateway make them
easier to hit.

## What was checked

- `go vet` on `pkg/iface/{media,mjpeg,rtsp,websocket}`, `pkg/sink/...` and `cmd/dhgateway`:
  no issue.
- `go test -race` on the same packages and `pkg/config`, and the media end-to-end tests
  of `cmd/dhgateway`: they pass.
- Not run in this review: the `openh264` build and its test (the library was not
  installed), `Dockerfile.gateway-cgo` and `make test-gateway-cgo`, and the new
  `gateway-cgo-tests.yml` workflow, which has not run on GitHub yet.

## Conformance with section 6.7.4

| Area | Result |
|---|---|
| Latest-item buffer ([buffer.go](../../pkg/iface/media/buffer.go)) | As specified. There is one lane for each call the workload takes and a slot of one, where a newer item replaces the older one. On `ErrBusy` the item goes back to the slot and is offered again after 250 ms. Answers are delivered in order, one at a time. Error answers and failed calls are not delivered, and their logs are throttled to one line every 5 s. |
| What a function is given | Body, content type, method and fields match the table for all four cases. Stream URLs are given without their password, in events, logs and span attributes. |
| `mjpeg` | Parts with and without a `Content-Length` are read. A frame is at most 32 MiB. The interface reconnects after 5 s. `frame_num` counts the frames that `processing_factor` skips. |
| `rtsp` | Only the requested media is set up. The interface reconnects after 5 s. Linear PCM is depacketized and turned little-endian. H.264 is decoded with OpenH264, and a gateway built without the tag refuses `media_type: video` at startup. |
| `websocket` | Each client has its own window and buffer, and answers go to the client that sent the message: text when the body is UTF-8, binary otherwise. `max_clients` defaults to the calls the workload takes, and one more client is answered 503. A client that leaves cancels its call. At shutdown, answers under way are sent and clients get close status 1001. |
| Sinks | All the fixes in the list of differences are present: RTP timestamps, network byte order for audio, the `websocket` sink reading its connection, `webhook` retries ending with the context, and the `mjpeg` sink failing the start on a taken port. |
| Images | The full image builds the gateway with `openh264` and checks that the library loads and that the build tag is present. The layer stays static. The TVM image runs the gateway with the `tvm` tag. |

## Findings

### 1. A busy workload shows up as gateway errors in telemetry

**Where:** [pkg/pipeline/gateway.go](../../pkg/pipeline/gateway.go#L321-L358), reached
from [pkg/iface/media/buffer.go](../../pkg/iface/media/buffer.go#L225-L240).
New in this change.

`Gateway.invoke` starts the span before `admit`. Every `ErrBusy` returned by `TryInvoke`
therefore ends as an error span, adds one to `dh.gateway.rejected` with `reason=busy`, and
writes an access-log line.

**Scenario:** an `mjpeg` interface at 30 frames/s shares the workload with an `http`
interface that keeps it busy. Each frame offered to an idle lane fails `TryInvoke`, and
each waiting item is retried every 250 ms. The result is about 30 error spans a second,
plus 4 a second for each lane. Section 6.7.4 treats these frames as replaced and counts
them in `dh.events.dropped`, but dashboards and alerts built on span status or
`rejected` will report the gateway as failing.

**Suggested fix:** check capacity before the span is created when the call does not wait,
or end a `TryInvoke` that got `ErrBusy` without the error status and without `rejected`.

### 2. `mjpeg` does not notice a stream that stalls

**Where:** [pkg/iface/mjpeg/server.go](../../pkg/iface/mjpeg/server.go#L105-L111).
Also in the old trigger, whose client has no timeout at all.

The HTTP client bounds only the dial, the TLS handshake and the response headers; once a
stream is open, reads have no deadline. A camera that keeps its connection open but stops
sending is never reconnected. This happens with a hung camera process, or with a proxy
between the gateway and the camera that holds its side of the connection. The rule "connect again 5 s after a stream ends" does not
cover this case. `rtsp` is not affected: gortsplib has its own read timeout.

**Suggested fix:** an idle timer, reset after each frame, that cancels the request when
no frame has arrived for a set time (for example 30 s); the existing reconnect loop then
takes over.

### 3. A websocket client that vanishes can lock out every other client

**Where:** [pkg/iface/websocket/server.go](../../pkg/iface/websocket/server.go#L265-L275).
Also in the old trigger.

The server neither pings its clients nor sets a read deadline. `max_clients` defaults to
`workers × concurrency`, which is 1 for most functions. A client that disappears without
closing its connection keeps that slot, and every new client is answered 503 until the
connection is found dead. This is common behind an ingress, which keeps its side of the TCP
connection open.

**Suggested fix:** ping each client at an interval and extend the read deadline in the
pong handler, as gorilla/websocket recommends.

### 4. The `rtsp` sink always takes UDP ports 8000 and 8001

**Where:** [pkg/sink/rtsp/rtsp.go](../../pkg/sink/rtsp/rtsp.go#L153-L154). Also in the
old sink.

The RTP and RTCP addresses are fixed. A configuration with two `rtsp` sinks, one on each
of two interfaces, fails at startup even when their `port` attributes differ. So does any
gateway where something else already listens on 8000. In both cases the error does not
point at the sink's configuration.

**Suggested fix:** make the two UDP ports attributes of the sink, or serve over TCP only
and leave the UDP addresses unset.

### 5. The `rtsp` sink decodes every JPEG to read its dimensions

**Where:** [pkg/sink/rtsp/rtsp.go](../../pkg/sink/rtsp/rtsp.go#L226-L263). Also in the
old sink.

`ensureJPEGDimensionsValid` fully decodes every frame only to learn whether its width
and height are multiples of 8. At 720p this costs several milliseconds of CPU per frame,
which counts against the CPU figures phase 3 reports.

**Suggested fix:** read the dimensions with `jpeg.DecodeConfig`, and decode in full only
when the frame has to be cropped.

### 6. H.264 frames of odd width or height get their colour misplaced

**Where:** [pkg/iface/rtsp/openh264.go](../../pkg/iface/rtsp/openh264.go#L79-L87) and
[pkg/iface/rtsp/video.go](../../pkg/iface/rtsp/video.go#L143-L166). Also in the old
runtime.

The C code packs `width / 2` chroma columns and `height / 2` rows. `image.NewYCbCr` with
4:2:0 subsampling expects `(width + 1) / 2` and `(height + 1) / 2`. With an odd dimension
the chroma planes are misaligned and the JPEG has skewed colour, without an error. Such
streams are rare, since encoders usually crop to even sizes.

**Suggested fix:** copy chroma rows of `(width + 1) / 2` bytes for `(height + 1) / 2`
rows, and size the planes the same way in `EncodeFrameToJPEG`.

### 7. Minor

- Section 10 asks the `mjpeg` benchmark for processed frames per second, dropped frames
  and CPU, but the phase 3 results give no dropped frames. The figure is 0 by
  construction, since the benchmark never overloads the function. Either state this next
  to the table or add a run with a slower handler.
- `make test-gateway-cgo` mounts the host module cache writable into a container that
  runs as root, which can leave root-owned files in the cache on a Linux host. The CI
  workflow mounts no cache and downloads the modules on every run.

## Still open

- Core runs of the media runtimes on a dev cluster: the one unchecked item of phase 3.
- The first run of `gateway-cgo-tests.yml` on GitHub, for amd64 and arm64.
- The TVM image builds that the doc lists as not run: the CUDA Dockerfile, `build.sh`
  with its provenance checks, and the amd64 and arm/v7 builds.
