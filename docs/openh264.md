<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# H.264 video and OpenH264

The `rtsp` interface can give the H.264 video of a camera to the function as JPEG
frames (`media_type: video`, `video_output: jpeg`), decoded with
[OpenH264](https://www.openh264.org/), Cisco's implementation of the codec. This page
says why that decoder is not in the images this project publishes, what works without
it, how to get an image that has it, and what to check before distributing one.

It is background for a decision, not legal advice.

## What is left out, and why

No published image contains an H.264 decoder:

| Image | Gateway | H.264 as JPEG frames |
|---|---|---|
| layer (`Dockerfile.layer`) | static binary | no |
| full (`Dockerfile.handler`), default build | static binary | no |
| TVM (`images/tvm`) | built with cgo for TVM only | no |

In a gateway without the decoder, a session with an H.264 stream to give as JPEG frames
ends with an error that names the build tag and `video_output: h264`. The error is
logged once, the function is never called, and the stream is looked at again every
minute; the gateway stays ready. Everything else works in every image:

- **MJPEG over RTSP** (RFC 2435), which many cameras offer on a second stream: its
  frames are JPEGs, given as they came. JPEG is not encumbered in the way H.264 is, and
  nothing is decoded.
- **H.264 not decoded** (`video_output: h264`): the function is given the H.264 of the
  stream, from the latest key frame up to the latest frame, and decodes it itself. The
  gateway takes the NAL units out of their RTP packets and writes them one after the
  other, as media servers such as MediaMTX do: it holds no H.264 decoder.
- Audio over RTSP, the `mjpeg` interface and every other interface.

The reason is not the licence of the code. OpenH264's source is under the BSD 2-clause
licence, and linking to it or redistributing it is not a problem. The reason is the
patents on H.264:

- The codec is covered by a patent pool (MPEG LA, now Via Licensing Alliance). The party
  that distributes an implementation is the one expected to hold a licence.
- Cisco pays the royalties of that pool for the binaries it builds and serves itself,
  when they are downloaded from Cisco onto the user's machine and the conditions of its
  [binary licence](https://www.openh264.org/BINARY_LICENSE.txt) are met. Its
  [FAQ](https://www.openh264.org/faq.html) is explicit that this does not extend to a
  library someone else compiles from the source.
- The packages of a Linux distribution, such as Debian's `libopenh264-8`, are compiled
  from the source by the distribution. An image that contains one distributes an H.264
  decoder without Cisco's cover.

Two facts may make this a small matter for a given distributor: the pool's terms have a
volume below which no royalty is due, and many of the patents have expired or will soon.
Whether either applies is for whoever handles licensing in the distributing organization
to say.

Until that is settled for this project, the decoder is opt-in at build time, as it has
always been: the processor that the gateway replaces was also published without it, and
video needed a build with the `openh264` tag on a machine that had the library.

## An image with video

`Dockerfile.handler` takes a build argument:

    docker build -f Dockerfile.handler --build-arg WITH_OPENH264=true -t my-registry/dh-handler:video .

With it the gateway is built with cgo and the `openh264` tag, and the OpenH264 package of
the image's Debian release is installed. The image carries the label
`org.digitalhub.openh264=true`; the default build has `false`. The build fails if the
gateway and the image do not match what the argument asked for.

Before pushing such an image to a registry others pull from, check with your
organization that it may distribute an H.264 decoder. Building and running it for
yourself is the situation the build tag has always covered.

The layer has no such argument: its gateway is mounted into images of any base, so it
must stay a static binary, and a gateway with the decoder needs the C library and
OpenH264 of one particular base.

## A gateway with video, without the image

    CGO_ENABLED=1 go build -tags openh264 -o dhgateway ./cmd/dhgateway

This needs the OpenH264 headers and library where it is built (`libopenh264-dev` on
Debian and Ubuntu, Homebrew's `openh264` on macOS) and the library where it runs.
`dhgateway version` lists the build tags.

## The test image

`Dockerfile.cgo` installs the distribution's OpenH264 so that the decoder is
tested, on a laptop and in CI ([test/cgo](../test/cgo/README.md)). It is a development
tool: the workflow builds it on the runner and keeps its layers in the workflow cache.
It is not pushed to a registry, and should not be.

## Alternatives that were considered

- **Fetching Cisco's binary when the container starts**, which is the arrangement
  Cisco's cover is made for. It needs network access at start, a library of exactly the
  version the gateway was linked against, and Cisco's notice and conditions respected in
  the product. Not done; it remains possible behind the same build tag.
- **Leaving decoding to the function.** This is `video_output: h264`: the gateway
  keeps the RTSP session, its reconnections and the interval, and the function decodes
  with a library it installs (PyAV, OpenCV). Whoever builds and distributes the image
  of the function with that library distributes its decoder: the wheels of PyAV and
  OpenCV on PyPI bundle FFmpeg's. A function can also read the camera itself.
- **Another decoder** (FFmpeg's libavcodec, a decoder written in Go) changes nothing:
  the patents are on the codec, not on one implementation, and only Cisco's binaries
  come with a licence of the pool.
