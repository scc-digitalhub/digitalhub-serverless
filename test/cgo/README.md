<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# The gateway with cgo

Two things the gateway does need cgo and a native library, and are left out of the
default build (`CGO_ENABLED=0`, a static binary):

| Build tag | What it adds | Library |
|---|---|---|
| `tvm` | the `tvm` workload: a compiled model run inside the gateway | `libtvm_runtime`, `libtvm_ffi` and the headers of `tvm-ffi` |
| `openh264` | H.264 given as JPEG frames by the `rtsp` interface (`video_output: jpeg`) | `libopenh264` |

`cuda` goes with `tvm` and adds the CUDA backend; it is built by `images/tvm` only.

A gateway built without `tvm` refuses a `tvm` workload at startup, with exit code 125 and
a message that names the tag. One built without `openh264` still reads video: MJPEG as
it comes and H.264 undecoded (`video_output: h264`); an H.264 camera it would have to
decode is reported in its log, once, with what to set.

## The image

[Dockerfile.cgo](../../Dockerfile.cgo) builds an image with the Go
toolchain and both libraries, so that these builds are tested the same way on a laptop
and in CI:

- the TVM runtime, compiled from the release that
  [images/tvm/release-images.json](../../images/tvm/release-images.json) pins, with the
  same options as the release workflow;
- three test models compiled for the architecture of the image, by
  [compile_model.py](../../cmd/dhgateway/testdata/tvm/compile_model.py);
- OpenH264, from the distribution.

It holds no source: the repository is mounted when it runs. It is a development tool,
built where it is used and not pushed to a registry.

    make test-gateway-cgo

or, step by step:

    docker build -f Dockerfile.cgo -t dhgateway-cgo .
    go mod download
    docker run --rm -e GOPROXY=off -v "$PWD":/src:ro -v "$(go env GOMODCACHE)":/go/pkg/mod:ro dhgateway-cgo

The first build compiles the TVM runtime and takes a few minutes; later builds reuse it.
The image is rebuilt only when the pinned TVM release, `compile_model.py` or the
Dockerfile changes. Both mounts are read-only: the container runs as root and leaves
nothing behind on the host. Without the second mount and `GOPROXY=off` the container
downloads the modules itself.

## What the run does

[test.sh](test.sh), the command of the image:

1. `go vet` with both tags.
2. Builds the gateway with both tags and the race detector, and with the TVM version and
   commit of the image, which a model must match to be served.
3. Tests the packages that use cgo: `pkg/workload/tvm` with a real model in the binding
   itself, `pkg/iface/rtsp` with the H.264 video of the benchmarks, and
   `pkg/iface/openinference`.
4. Runs the whole end-to-end suite of `cmd/dhgateway` against that gateway. The tests
   that serve a compiled model over REST and gRPC run here and nowhere else: without a
   gateway with the `tvm` tag they are skipped.

Anything else runs the same way, for example a shell with the libraries in place:

    docker run --rm -it -v "$PWD":/src:ro dhgateway-cgo bash
    go build -tags "tvm openh264" -o /tmp/dhgateway ./cmd/dhgateway

## Not covered

- CUDA. `images/tvm/Dockerfile.cuda` compiles and links it against a stub of the driver
  and checks that a gateway without a GPU says so; inference on a GPU needs one.
- The regression fixtures of `pkg/workload/tvm/tvmrelax` (`TVM_TEST_FIXTURES`), which are
  not in this repository.

## Images that ship these builds

| Image | Gateway |
|---|---|
| layer (`Dockerfile.layer`) | static, no tag: it is mounted into images of any base |
| full (`Dockerfile.handler`) | static, no tag; `openh264` only when built with `--build-arg WITH_OPENH264=true` |
| TVM (`images/tvm`) | `tvm`, and `tvm cuda` for the CUDA image |

No published image has the H.264 decoder: the patents on H.264 make distributing one a
decision of whoever distributes it ([docs/openh264.md](../../docs/openh264.md)). The
image of this directory has it in order to test it, and is not published.
