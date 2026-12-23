# Review: phase 4 and the video modes of `rtsp`

Reviewed on 2026-12-23 against [serverless-gateway.md](serverless-gateway.md), section 6.7.4,
section 6.11 and the phase 4 checklist of section 9.

| Commit | Subject |
|---|---|
| `2a4cd62` | phase 4: nuclio removal |
| `0867c91` | explicit video modes added |

## Summary

Phase 4 does what its checklist says. The processor, its triggers, runtimes and sinks
are gone. `go.mod` has no Nuclio module left, and nothing outside the design document
and the behaviour-test notes refers to the removed code. The Dockerfiles, the Makefile,
the workflows and the version bump script agree on the new names. No defect was found
in the phase 4 commit. Finding 6 is a latent issue in `Dockerfile.handler`, and
finding 5 lists text that the video commit has made wrong.

The video commit adds MJPEG over RTSP and `video_output: h264`. The MJPEG path and the
choice of track are correct. The new findings are in the undecoded H.264 path, and two
of them were reproduced with real streams:

- Finding 1: a stream without periodic IDR frames never gives an event, or stops giving
  them after a while. Nothing is logged.
- Finding 2: a key frame that carries its SPS but not its PPS gives events that FFmpeg
  cannot decode.

Findings 1 and 2 should be fixed, or documented as limits, before `video_output: h264`
is announced. Finding 3 concerns the cost of the event format. It is easier to change
now, before functions are written against it.

## What was checked

- `go vet ./...` and `go test -race ./...` on the whole module: they pass.
- `go vet` and `go test -race` with `-tags openh264` on `pkg/iface/rtsp`, on macOS with
  libopenh264: they pass. This covers the decoded path after its refactoring into
  `decodedSource`.
- The media end-to-end tests of `cmd/dhgateway`, with a Python interpreter
  (`DH_TEST_PYTHON`), so that none is skipped: they pass, including
  `TestRTSPH264ReachesAPythonFunctionUndecoded`.
- `bitstreamSource` fed with an x264 intra-refresh stream (finding 1), and Annex B
  groups decoded with FFmpeg 7 (findings 1 and 2). This used a temporary test that was
  not committed.
- Not run in this review: the image builds (`Dockerfile.layer`, `Dockerfile.handler`,
  `Dockerfile.cgo`), `make test-gateway-cgo`, the workflows, the pytest suite of
  `test/openinference`, and the scenarios of `test/`.

## Conformance

| Area | Result |
|---|---|
| Removal | `cmd/processor`, `pkg/processor`, `integration_tests/`, `test/nuclio-wrapper/` and the Python helper are gone. `go.mod` has no Nuclio module left. Searching the tree for `nuclio`, `cmd/processor`, `pkg/processor`, `processor.yaml`, `run-gateway.sh` and the old Dockerfile names finds only the design document and the notes that say the golden files were recorded from the processor. |
| Images | `Dockerfile.layer` and `Dockerfile.handler` have the layout of section 4.1 and no `onbuild`, `uhttpc` or `nuclio.txt`. Both release workflows pass `GIT_TAG`. `.github/scripts/bumpver.py` edits the two files by their new names. The `.dockerignore` whitelist covers what `Dockerfile.cgo` copies. |
| CI | `gateway-tests.yml` replaces `openinference-tests.yml`. It vets `cmd`, `pkg` and `test`, and runs the gateway tests with `-race`, the worker's pytest suite and the behaviour tests. `gateway-cgo-tests.yml` follows the rename of `Dockerfile.cgo`. |
| `video_output: jpeg` | An MJPEG track is preferred to an H.264 one, and only the chosen media is set up. Packets of other payload types are ignored. MJPEG frames are given as they came, with the size read from the header. Without OpenH264, an H.264-only stream ends the session with an error that names `video_output: h264` (finding 4). |
| `video_output: h264` | Annex B output from the latest random access unit. Parameter sets are inserted before a key frame that does not carry them, and a delimiter stays first. Units without a picture are not counted as frames. The events are cut with their capacity limited to their length, so later appends never reach what an event was given. The operation is `segment`. Exceptions are in findings 1 and 2. |

## Findings

### 1. `video_output: h264` stalls on a stream without periodic IDR frames

**Where:** [pkg/iface/rtsp/bitstream.go](../../pkg/iface/rtsp/bitstream.go#L108-L135).
New in this change.

A group starts only where `h264.IsRandomAccess` is true. mediacommon counts an IDR as
random access. It counts a recovery-point SEI only when `recovery_frame_cnt` is 0. The
recovery points of intra refresh, and of other encoders that refresh gradually, have a
count above 0. The design describes the group as starting at "an IDR, or a recovery
point", but these recovery points never start one. On such a stream:

- **The gateway joined after the stream's only IDR:** `b.group` stays `nil`, and the
  function is never called.
- **The gateway joined at the IDR:** the group grows with every frame. Each event carries
  everything since that IDR, so its size and the function's decoding time grow without
  bound. At 32 MiB the group is marked `full`, `fresh` is never set again, and events stop.

In both cases the session stays open and nothing is logged, so no reconnection happens.
Cameras with a very long GOP reach the same limit: at 4 Mbit/s a group fills 32 MiB in
about 67 s.

**Reproduced:** an x264 stream with `intra-refresh=1:keyint=60` has one IDR and a
recovery point every 60 frames. Fed to `bitstreamSource`, it gave events of 10, 20,
…, 360 frames, never restarting a group.

Starting the group at a recovery point with a non-zero count would not be enough on its
own. With its default flags, FFmpeg (and therefore PyAV) outputs no picture until the
recovery is complete. A group that starts at such a point and ends at the next one
decoded to 0 frames in the same test.

**Suggested fix:**

- Log a warning when a group fills. Also log one when no key frame has arrived some
  seconds after the session started.
- Then either state in the README and section 6.7.4 that `video_output: h264` needs a
  stream with periodic IDR frames, or support gradual refresh. That means reading
  `recovery_frame_cnt` and keeping the previous group until the new one has passed its
  recovery count.

The decoded path (`decodedSource`) waits for an IDR too (`containsIDR`). That was already
true before this change, and it has the first of the two failures above.

### 2. A key frame with its SPS but without its PPS gets them in the wrong order

**Where:** [pkg/iface/rtsp/bitstream.go](../../pkg/iface/rtsp/bitstream.go#L116-L121).
New in this change.

The stored SPS and PPS are each written only when the access unit lacks them. Take a key
frame that carries an SPS but no PPS. Its group starts with the stored PPS, followed by
the access unit with the SPS. A decoder that starts on that group reads a PPS whose SPS
it has not seen yet.

**Reproduced:** FFmpeg on the synthetic video of the benchmarks, with the parameter sets
in the order PPS, SPS. It reports `sps_id 0 out of range` and `non-existing PPS 0
referenced` and outputs no frame out of 30. In the right order it outputs all 30.

Few encoders repeat the SPS without the PPS, so this is rare. When it happens, though,
every event of the group fails to decode.

**Suggested fix:** when either set is missing from a key frame, write both stored sets,
SPS first, before the access unit. The loop above has already updated them from the
access unit, so they are the right ones, and a repeated SPS does no harm. A case in
`TestTheParameterSetsComeBeforeEveryKeyFrame` with an access unit of SPS and IDR would
cover it.

### 3. Each event resends the whole group, and the function decodes it again

**Where:** [pkg/iface/rtsp/bitstream.go](../../pkg/iface/rtsp/bitstream.go#L163-L182) and
the PyAV example of the [README](../../README.md#L300-L325). New in this change, by
design.

Each event decodes on its own, so a function that follows the README creates a codec
for each event and decodes every frame since the key frame. On average that is half a
GOP for each event.

**Scenario:** a camera at 30 frames/s with a 2 s GOP and `processing_interval: 100`.
Each event holds 30 frames on average, so the function decodes about 300 frames/s to
look at 10 of them, ten times the decoding of the stream itself. The worker socket
carries the same bytes again and again. At the default interval of 2000 ms the cost is
moderate, about half the frame rate of the stream.

**Suggested fix:** keep the self-contained event, and add fields that let a stateful
function skip what it has seen:

- a group number, which changes at each key frame;
- the byte offset where the frames that are new since the previous event begin.

A function with one worker can then keep its decoder between events and feed only the
new bytes. Mention the cost in the README next to the example.

### 4. An H.264 camera without a decoder now runs as "ready" for ever

**Where:** [pkg/iface/rtsp/video.go](../../pkg/iface/rtsp/video.go#L54-L57) and
[pkg/iface/rtsp/server.go](../../pkg/iface/rtsp/server.go#L185-L186). New in this change,
as section 6.7.4 decides.

Before this change, `media_type: video` in a gateway without OpenH264 exited 125 at
startup. Now the default `video_output: jpeg` is accepted, because the codec of the
camera is known only in a session. Take a camera that sends only H.264, behind any
published image:

- The gateway reports ready.
- It loads the function, then sends a DESCRIBE to the camera every 5 s.
- It logs a warning each time.
- It never calls the function.

To Kubernetes and to Core's run status the deployment looks healthy. The error does not
go away by retrying.

**Suggested fix:**

- Log `ErrNoH264` once at error level, and retry after a longer interval, such as 60 s.
  A camera that switches codecs is still picked up.
- Optionally, report the interface in `/ready` as not connected while no session has
  succeeded.

### 5. Text that the video modes made wrong

New in this change.

- [Dockerfile.handler](../../Dockerfile.handler#L20-L21): "Without it the gateway is the
  static binary of the layer, and refuses media_type: video at startup." It now accepts
  video. It gives MJPEG, and H.264 with `video_output: h264`.
- [serverless-gateway.md](serverless-gateway.md#L1390-L1404), section 6.11, has three
  statements that are now wrong:
  - "a gateway built without it refuses at startup, with exit 125, the configuration
    that needs it". This is still true of `tvm`, but not of `openh264`.
  - The `openh264` row of the build-tag table, "H.264 video for `rtsp` (`media_type:
    video`)", should read "H.264 given as JPEG frames".
  - "both refuse RTSP video unless the full image was built for it".
- The phase 3 checklist says that a gateway without the decoder "refuses `rtsp` with
  `media_type: video` at startup". That was true when phase 3 was done. A note that the
  video modes changed it would avoid confusion.

### 6. The wheels of `Dockerfile.handler` are built on another Debian than the image

**Where:** [Dockerfile.handler](../../Dockerfile.handler#L68) and
[line 100](../../Dockerfile.handler#L100). In the image as phase 4 has it.

The image runs on `python:<version>-slim-${DEBIAN_RELEASE}`, pinned to `trixie`. The
`python-wheels` stage uses `python:<version>-slim`, which follows the latest Debian. The
two agree today. When the default moves to the next release, wheels built there from
source distributions will be linked against a newer glibc than the image has. Those
wheels fail when they are imported, not at build time.

**Suggested fix:** use `python:${PYTHON_VERSION}-slim-${DEBIAN_RELEASE}` for the wheels
stage too.

## Still open

- The release builds: `Dockerfile.layer` and `Dockerfile.handler` for five Python
  versions and two architectures. Only linux/arm64 with Python 3.12 has been built.
  Neither file is built by CI before a release.
- The first runs of `gateway-tests.yml` and `gateway-cgo-tests.yml` on GitHub.
- The Core release that emits the new contract (the open item of phase 4).
- Core runs of the media runtimes on a dev cluster (the open item of phase 3), which
  now include `video_output: h264` against a real camera.
