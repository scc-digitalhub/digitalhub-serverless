# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

SHELL := /bin/bash

# Where the images are tagged for, and with which label.
SERVERLESS_DOCKER_REPO ?= ghcr.io/scc-digitalhub/digitalhub-serverless
SERVERLESS_LABEL ?= latest
# The Python of the images, and the interpreter of the tests: the worker needs
# nothing installed, its own tests need pytest.
PYTHON_VERSION ?= 3.12
PYTHON ?= python3
CONTAINER_TOOL ?= docker

GO_LINK_FLAGS ?= -s -w

#
#  Must be first target
#
.PHONY: all
all:
	$(error "Please pick a target (run 'make targets' to view targets)")

.PHONY: targets
targets:
	@awk -F: '/^[^ \t="]+:/ && !/PHONY/ {print $$1}' Makefile | sort -u

#
# The gateway (docs/design/serverless-gateway.md)
#

# the static binary of the images, in .bin/
.PHONY: dhgateway
dhgateway:
	CGO_ENABLED=0 go build -ldflags="$(GO_LINK_FLAGS) -X main.version=$(SERVERLESS_LABEL)" -o .bin/dhgateway ./cmd/dhgateway

.PHONY: build
build: dhgateway
	@echo Done.

#
# Tests
#

# Unit and end-to-end tests of the gateway, the tests of the Python worker,
# the behaviour of the handler API, the transparency of the gateway in front
# of a server, and the conformance of the workers to the worker protocol.
.PHONY: test
test:
	DH_TEST_PYTHON=$(PYTHON) go test ./cmd/dhgateway/ ./pkg/...
	cd py && $(PYTHON) -m pytest -q tests
	DH_TEST_PYTHON=$(PYTHON) go test ./test/behaviour/ ./test/conformance/ ./test/worker/

# The openai interface with the official Python client, against a scripted
# server directly and through the gateway. PYTHON needs the packages of
# test/openai/requirements.txt.
.PHONY: test-openai
test-openai:
	$(PYTHON) -m pytest -q test/openai

# The gateway as a sidecar: two containers that share a network namespace, as
# those of a pod do. Needs a container engine.
.PHONY: test-sidecar
test-sidecar:
	DOCKER=$(CONTAINER_TOOL) sh test/sidecar/run.sh

.PHONY: test-gateway
test-gateway: test

# What the gateway does through cgo: the TVM workload and H.264 for the rtsp
# interface. They are built and tested in an image that has the libraries.
GATEWAY_CGO_IMAGE ?= dhgateway-cgo

# the toolchain with the TVM runtime, the test models and OpenH264; see test/cgo/README.md
.PHONY: gateway-cgo-image
gateway-cgo-image:
	$(CONTAINER_TOOL) build -f Dockerfile.cgo -t $(GATEWAY_CGO_IMAGE) .

# Builds the gateway with the tvm and openh264 tags in that image and tests it.
# The modules are downloaded here and given to the container read-only: it
# runs as root and must not leave files of its own in the cache of the host.
.PHONY: test-gateway-cgo
test-gateway-cgo: gateway-cgo-image
	go mod download
	$(CONTAINER_TOOL) run --rm -e GOPROXY=off -v "$(CURDIR)":/src:ro \
		-v "$(shell go env GOMODCACHE)":/go/pkg/mod:ro \
		$(GATEWAY_CGO_IMAGE)

# the benchmarks of test/bench, against the gateway
.PHONY: bench
bench:
	go run ./test/bench

#
# Images
#

# The layer is the same for every Python version; the layer with the SDK and
# the full image are built for one.
SERVERLESS_LAYER_IMAGE ?= $(SERVERLESS_DOCKER_REPO)/digitalhub-serverless:$(SERVERLESS_LABEL)
SERVERLESS_SDK_LAYER_IMAGE ?= $(SERVERLESS_DOCKER_REPO)/digitalhub-serverless-sdk:$(PYTHON_VERSION)-$(SERVERLESS_LABEL)
SERVERLESS_HANDLER_IMAGE ?= $(SERVERLESS_DOCKER_REPO)/python-runtime:$(PYTHON_VERSION)-$(SERVERLESS_LABEL)

# the layer: /opt/dh with the gateway, uv and the Python worker
.PHONY: layer-image
layer-image:
	$(CONTAINER_TOOL) build -f Dockerfile.layer --target layer \
		--build-arg GIT_TAG=$(SERVERLESS_LABEL) \
		-t $(SERVERLESS_LAYER_IMAGE) .

# the layer with the SDK: the same, and the wheels of the DigitalHub SDK and runtimes
.PHONY: layer-sdk-image
layer-sdk-image:
	$(CONTAINER_TOOL) build -f Dockerfile.layer --target layer-sdk \
		--build-arg PYTHON_VERSION=$(PYTHON_VERSION) \
		--build-arg GIT_TAG=$(SERVERLESS_LABEL) \
		-t $(SERVERLESS_SDK_LAYER_IMAGE) .

# The full image: Python, the SDK and the same /opt/dh. WITH_OPENH264=true
# adds H.264 video for the rtsp interface; read docs/openh264.md before
# publishing an image built with it.
WITH_OPENH264 ?= false

.PHONY: handler-image
handler-image:
	$(CONTAINER_TOOL) build -f Dockerfile.handler \
		--build-arg PYTHON_VERSION=$(PYTHON_VERSION) \
		--build-arg GIT_TAG=$(SERVERLESS_LABEL) \
		--build-arg WITH_OPENH264=$(WITH_OPENH264) \
		-t $(SERVERLESS_HANDLER_IMAGE) .

.PHONY: docker-images
docker-images: layer-image layer-sdk-image handler-image
	@echo Done.

#
# Misc
#

.PHONY: fmt
fmt:
	gofmt -s -w cmd pkg test

.PHONY: modules
modules:
	@go mod download
