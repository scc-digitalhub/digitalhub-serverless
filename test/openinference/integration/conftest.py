#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
Starts the example services (test/openinference/examples), each in its own
gateway, for the duration of the test session.

Environment:
  OI_GATEWAY_BIN      gateway binary to use; built from cmd/dhgateway when unset
  OI_PYTHON           Python running the handlers (needs numpy); defaults to the
                      interpreter running the tests
  OI_EXTERNAL         set to 1 when the services are already running: nothing is
                      built or started, and the ports are the ones in the examples'
                      dh-gateway.yaml

Each started service listens on free ports, written into a copy of its
dh-gateway.yaml, so no fixed port needs to be available.
"""

import os
import re
import socket
import signal
import subprocess
import sys
import time
from dataclasses import dataclass, field
from pathlib import Path

import grpc
import pytest
import requests

from helpers import OPENINFERENCE_DIR

import grpc_service_pb2 as pb  # noqa: E402
import grpc_service_pb2_grpc as pb_grpc  # noqa: E402

REPOSITORY = OPENINFERENCE_DIR.parent.parent
EXAMPLES = OPENINFERENCE_DIR / "examples"
STARTUP_TIMEOUT = 90
MAX_MESSAGE = 64 * 1024 * 1024


@dataclass
class Service:
    directory: str
    model: str
    version: str
    rest_port: int = None
    grpc_port: int = None
    health_port: int = None
    process: subprocess.Popen = None
    log: Path = None
    _http: requests.Session = field(default_factory=requests.Session)
    _channel: grpc.Channel = None

    @property
    def url(self):
        return f"http://127.0.0.1:{self.rest_port}/v2"

    @property
    def grpc_target(self):
        return f"127.0.0.1:{self.grpc_port}"

    @property
    def http(self):
        return self._http

    @property
    def stub(self):
        if self._channel is None:
            self._channel = grpc.insecure_channel(self.grpc_target, options=[
                ("grpc.max_send_message_length", MAX_MESSAGE),
                ("grpc.max_receive_message_length", MAX_MESSAGE),
            ])
        return pb_grpc.GRPCInferenceServiceStub(self._channel)

    def infer(self, body, path=None):
        """POSTs body (a dict, or raw text) to the model's REST infer endpoint."""
        url = f"{self.url}/models/{self.model}/infer" if path is None else self.url + path
        if isinstance(body, (str, bytes)):
            return self._http.post(url, data=body, headers={"Content-Type": "application/json"}, timeout=60)
        return self._http.post(url, json=body, timeout=60)

    def grpc_infer(self, request):
        return self.stub.ModelInfer(request, timeout=60)

    def log_tail(self, lines=60):
        if not self.log or not self.log.exists():
            return ""
        return "\n".join(self.log.read_text(errors="replace").splitlines()[-lines:])

    def close(self):
        self._http.close()
        if self._channel is not None:
            self._channel.close()


SERVICES = {
    "echo": Service("tensor_echo", "echo", "1"),
    "classifier": Service("linear_classifier", "classifier", "3"),
    "text": Service("text_service", "text", "1"),
}

PORT_ATTRIBUTE = re.compile(r"^(\s*(rest_port|grpc_port):\s*)(\d+)\s*$", re.MULTILINE)
HEALTH_ADDRESS = re.compile(r'^(health:\s*\{address:\s*"127\.0\.0\.1:)(\d+)("\})\s*$', re.MULTILINE)


def free_ports(count):
    """count distinct free ports: the sockets stay bound until all are chosen, so
    the OS cannot hand out the same port twice. A port can still be taken by
    another process before the gateway binds it."""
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


def configured_ports(service):
    """The ports in the example's dh-gateway.yaml (for services started by hand)."""
    ports = {name: int(port) for _, name, port in
             PORT_ATTRIBUTE.findall((EXAMPLES / service.directory / "dh-gateway.yaml").read_text())}
    return ports["rest_port"], ports["grpc_port"]


def write_config(service, directory):
    """A copy of the example's dh-gateway.yaml listening on the service's ports."""
    ports = {"rest_port": service.rest_port, "grpc_port": service.grpc_port}
    source = (EXAMPLES / service.directory / "dh-gateway.yaml").read_text()
    config, replaced = PORT_ATTRIBUTE.subn(lambda m: f"{m.group(1)}{ports[m.group(2)]}", source)
    assert replaced == 2, f"{service.directory}/dh-gateway.yaml must set rest_port and grpc_port"
    config, replaced = HEALTH_ADDRESS.subn(lambda m: f"{m.group(1)}{service.health_port}{m.group(3)}", config)
    assert replaced == 1, f"{service.directory}/dh-gateway.yaml must set the health address"
    path = directory / f"{service.directory}-dh-gateway.yaml"
    path.write_text(config)
    return path


def build_gateway(directory):
    binary = directory / "dhgateway"
    env = dict(os.environ, CGO_ENABLED="0")
    result = subprocess.run(["go", "build", "-o", str(binary), "./cmd/dhgateway"],
                            cwd=REPOSITORY, env=env, capture_output=True, text=True)
    if result.returncode != 0:
        pytest.exit(f"cannot build the gateway:\n{result.stderr}", returncode=1)
    return binary


def ready(service):
    try:
        if not service.http.get(f"{service.url}/models/{service.model}/ready", timeout=2).json().get("ready"):
            return False
        return service.stub.ServerReady(pb.ServerReadyRequest(), timeout=2).ready
    except (requests.RequestException, grpc.RpcError, ValueError):
        return False


def start(service, binary, python, logs):
    directory = EXAMPLES / service.directory
    config = write_config(service, logs)
    service.log = logs / f"{service.directory}.log"
    env = dict(
        os.environ,
        # the function, and the worker package of this repository
        PYTHONPATH=os.pathsep.join([str(directory), str(REPOSITORY / "py")]),
        DH_PYTHON=python,
    )
    with open(service.log, "wb") as log:
        service.process = subprocess.Popen(
            [str(binary), "run", "--config", str(config)],
            cwd=REPOSITORY, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)


def stop(service):
    if service.process is None or service.process.poll() is not None:
        return
    os.killpg(service.process.pid, signal.SIGTERM)
    try:
        service.process.wait(timeout=15)
    except subprocess.TimeoutExpired:
        os.killpg(service.process.pid, signal.SIGKILL)
        service.process.wait()


@pytest.fixture(scope="session")
def services(tmp_path_factory):
    external = os.environ.get("OI_EXTERNAL") == "1"
    if external:
        for service in SERVICES.values():
            service.rest_port, service.grpc_port = configured_ports(service)
    else:
        workdir = tmp_path_factory.mktemp("openinference")
        binary = os.environ.get("OI_GATEWAY_BIN") or build_gateway(workdir)
        python = os.environ.get("OI_PYTHON", sys.executable)
        ports = iter(free_ports(3 * len(SERVICES)))
        for service in SERVICES.values():
            service.rest_port, service.grpc_port, service.health_port = next(ports), next(ports), next(ports)
            start(service, binary, python, workdir)

    try:
        deadline = time.monotonic() + STARTUP_TIMEOUT
        pending = list(SERVICES.values())
        while pending:
            for service in list(pending):
                if service.process is not None and service.process.poll() is not None:
                    pytest.exit(f"service {service.model} exited:\n{service.log_tail()}", returncode=1)
                if ready(service):
                    pending.remove(service)
            if pending and time.monotonic() > deadline:
                details = "\n\n".join(f"{s.model}:\n{s.log_tail()}" for s in pending)
                pytest.exit(f"services not ready after {STARTUP_TIMEOUT}s:\n{details}", returncode=1)
            time.sleep(0.25)
        yield SERVICES
    finally:
        for service in SERVICES.values():
            service.close()
            if not external:
                stop(service)


@pytest.fixture(scope="session")
def echo(services):
    return services["echo"]


@pytest.fixture(scope="session")
def classifier(services):
    return services["classifier"]


@pytest.fixture(scope="session")
def text(services):
    return services["text"]


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_makereport(item, call):
    """Attaches the services' recent logs to failing tests."""
    outcome = yield
    report = outcome.get_result()
    if report.when == "call" and report.failed:
        for service in SERVICES.values():
            if service.log:
                report.sections.append((f"{service.model} service log", service.log_tail(30)))
