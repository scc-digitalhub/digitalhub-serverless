# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0
"""
Starts a scripted server of the OpenAI APIs (test/openai/mock) and a gateway
with an openai interface in front of it, for the duration of the test session.
The tests run the official Python client against both and compare.

Environment:
  OPENAI_GATEWAY_BIN   gateway binary to use; built from cmd/dhgateway when unset
  OPENAI_MOCK_BIN      mock server to use; built from test/openai/mock when unset
"""

import os
import signal
import socket
import subprocess
import time
from dataclasses import dataclass
from pathlib import Path

import pytest
import requests
from openai import OpenAI

REPOSITORY = Path(__file__).resolve().parent.parent.parent
STARTUP_TIMEOUT = 60
MODEL = "mock-model"

CONFIG = """
version: 1
name: openai-conformance
workload:
  kind: server
  http: http://127.0.0.1:{upstream}
  readiness: {{httpGet: /health, models: [{model}], period: 100ms}}
interfaces:
  - {{kind: openai, port: {port}, provider: mock}}
health: {{address: "127.0.0.1:{health}"}}
metrics: {{prometheus: true}}
"""


def free_ports(count):
    sockets = []
    try:
        for _ in range(count):
            sock = socket.socket()
            sockets.append(sock)
            sock.bind(("127.0.0.1", 0))
        return [sock.getsockname()[1] for sock in sockets]
    finally:
        for sock in sockets:
            sock.close()


def build(package, binary):
    result = subprocess.run(["go", "build", "-o", str(binary), package], cwd=REPOSITORY,
                            env=dict(os.environ, CGO_ENABLED="0"), capture_output=True, text=True)
    if result.returncode != 0:
        pytest.exit(f"cannot build {package}:\n{result.stderr}", returncode=1)
    return binary


def spawn(arguments, log):
    with open(log, "wb") as output:
        return subprocess.Popen([str(argument) for argument in arguments], cwd=REPOSITORY,
                                stdout=output, stderr=subprocess.STDOUT, start_new_session=True)


def stop(process):
    if process is None or process.poll() is not None:
        return
    os.killpg(process.pid, signal.SIGTERM)
    try:
        process.wait(timeout=15)
    except subprocess.TimeoutExpired:
        os.killpg(process.pid, signal.SIGKILL)
        process.wait()


def wait_for(url, what, log):
    deadline = time.monotonic() + STARTUP_TIMEOUT
    while time.monotonic() < deadline:
        try:
            if requests.get(url, timeout=2).status_code == 200:
                return
        except requests.RequestException:
            pass
        time.sleep(0.1)
    pytest.exit(f"{what} is not ready after {STARTUP_TIMEOUT}s:\n{Path(log).read_text(errors='replace')[-4000:]}", returncode=1)


@dataclass
class Target:
    """Where a client sends its requests: the server itself, or the gateway."""
    name: str
    url: str            # the base URL of the API, with /v1
    health: str = None  # of the gateway

    def client(self, **options):
        options.setdefault("max_retries", 0)
        return OpenAI(base_url=self.url, api_key="sk-conformance-key", **options)

    @property
    def root(self):
        return self.url.removesuffix("/v1")


@dataclass
class Stack:
    direct: Target
    gateway: Target
    gateway_log: Path

    def stats(self):
        """What the mock server saw."""
        return requests.get(self.direct.root + "/mock/stats", timeout=5).json()

    def metrics(self):
        """The metrics of the gateway, as its Prometheus endpoint gives them."""
        return requests.get(self.gateway.health + "/metrics", timeout=5).text


@pytest.fixture(scope="session")
def stack(tmp_path_factory):
    workdir = tmp_path_factory.mktemp("openai")
    gateway_binary = os.environ.get("OPENAI_GATEWAY_BIN") or build("./cmd/dhgateway", workdir / "dhgateway")
    mock_binary = os.environ.get("OPENAI_MOCK_BIN") or build("./test/openai/mock", workdir / "mock")
    upstream, port, health = free_ports(3)
    processes = []
    try:
        processes.append(spawn([mock_binary, "-address", f"127.0.0.1:{upstream}", "-models", MODEL], workdir / "mock.log"))
        wait_for(f"http://127.0.0.1:{upstream}/health", "the mock server", workdir / "mock.log")

        config = workdir / "dh-gateway.yaml"
        config.write_text(CONFIG.format(upstream=upstream, port=port, health=health, model=MODEL))
        processes.append(spawn([gateway_binary, "run", "--config", config], workdir / "gateway.log"))
        wait_for(f"http://127.0.0.1:{health}/ready", "the gateway", workdir / "gateway.log")

        yield Stack(
            direct=Target("direct", f"http://127.0.0.1:{upstream}/v1"),
            gateway=Target("gateway", f"http://127.0.0.1:{port}/v1", health=f"http://127.0.0.1:{health}"),
            gateway_log=workdir / "gateway.log",
        )
    finally:
        for process in reversed(processes):
            stop(process)


@pytest.fixture
def lone_stack(tmp_path):
    """A mock server and a gateway of their own, for a test that stops the
    server. It gives the stack and the function that stops the server."""
    gateway_binary = os.environ.get("OPENAI_GATEWAY_BIN") or build("./cmd/dhgateway", tmp_path / "dhgateway")
    mock_binary = os.environ.get("OPENAI_MOCK_BIN") or build("./test/openai/mock", tmp_path / "mock")
    upstream, port, health = free_ports(3)
    mock = spawn([mock_binary, "-address", f"127.0.0.1:{upstream}", "-models", MODEL], tmp_path / "mock.log")
    gateway = None
    try:
        wait_for(f"http://127.0.0.1:{upstream}/health", "the mock server", tmp_path / "mock.log")
        config = tmp_path / "dh-gateway.yaml"
        config.write_text(CONFIG.format(upstream=upstream, port=port, health=health, model=MODEL))
        gateway = spawn([gateway_binary, "run", "--config", config], tmp_path / "gateway.log")
        wait_for(f"http://127.0.0.1:{health}/ready", "the gateway", tmp_path / "gateway.log")
        yield Stack(
            direct=Target("direct", f"http://127.0.0.1:{upstream}/v1"),
            gateway=Target("gateway", f"http://127.0.0.1:{port}/v1", health=f"http://127.0.0.1:{health}"),
            gateway_log=tmp_path / "gateway.log",
        ), lambda: stop(mock)
    finally:
        stop(gateway)
        stop(mock)


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_makereport(item, call):
    """Attaches the recent log of the gateway to failing tests."""
    outcome = yield
    report = outcome.get_result()
    if report.when == "call" and report.failed and "stack" in item.funcargs:
        log = item.funcargs["stack"].gateway_log
        if log.exists():
            report.sections.append(("gateway log", "\n".join(log.read_text(errors="replace").splitlines()[-30:])))
