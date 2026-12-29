<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Proposal for Core: the gateway in front of containers and model servers

Status: proposal, 2026-12-28. Phase 7 of the
[plan](serverless-gateway-plan.md) of the [serverless gateway](serverless-gateway.md). What it says of Core is read from
the `main` branch of `digitalhub-core` at commit `e56c923` (2026-12-23), which is past
release 0.16.0: section 2 lists what was read.

## 1. What is proposed

This proposal is about the runtimes whose workload is **not** a function: a container
the user brings (`container`), and the model servers Core starts (`sklearnserve`,
`mlflowserve`, `vllmserve-*`, and the three that came to `main` after release 0.16.0:
`ollamaserve`, `sglangserve` and `teiserve`). `huggingfaceserve` is deprecated in Core
and is left out.

The function runtimes are another change, and the first one. `python`, `openinference`,
`guardrail` and `hydra` are functions, and this repository runs a function under the
gateway since the switch of phase 4. Core's `main` still writes a Nuclio
`function.yaml` for all four and starts `/opt/nuclio/processor`. What Core has to
change for them is section 3 of the [plan](serverless-gateway-plan.md). `tvm+serve` needs nothing: its serving
image is built here and starts the gateway itself, from the variables Core sets today.

For a container and for a model server, Core would put `dhgateway` in front of the
process that already serves the protocol. The gateway relays; it does not change requests or answers. What a run gains
is what a function already has:

| What | Today, for these runtimes | With the gateway |
|---|---|---|
| Readiness | Core defines no probe for these pods; a run is `RUNNING` when its pod is | One endpoint, `:8082/ready`, that passes when the server answers its own check and, where asked, lists its models and has answered one real request. The service port opens only then |
| Telemetry | whatever the engine emits, in its own names | one span and one access-log line for each call, in the same names for every runtime; the GenAI conventions for OpenAI-compatible engines (model, token usage, time to first token); the trace of the client carried to the engine |
| Limits | none in front of the engine | calls in flight, a queue time, a deadline for each call, each optional |
| Errors | the engine's, or a broken connection | the engine's as they are; the gateway's own carry `X-DH-Gateway-Error` (`upstream`, `timeout`, `busy`, `shutdown`), so a client can tell a model server that is loading from one that failed |
| Stop | SIGTERM to the engine | calls in flight are finished within the drain time, then the engine is stopped |

What it costs is one more hop on the same host. Measured on the reference laptop, with
client, gateway and a server that does no work sharing the machine
([test/bench](../../test/bench/README.md)):

| | Added by the gateway |
|---|---|
| A small request | 0.1 ms at the median, 0.13 ms of CPU |
| A token stream | the first token 0.5 ms later, of which 0.35 ms is what any proxy adds; the gaps between tokens unchanged |
| A 5 MB multimodal prompt | 0.3 to 0.6 ms, with the body read for its model name |
| A tensor of 0.6 MB over gRPC | 0.5 ms |
| A WebSocket message and its answer | 0.06 ms |
| An `ext_proc` exchange of four phases | 0.34 ms |
| Memory | 22 to 28 MiB resident, whatever the size of the bodies it relays |

Against an inference of tens of milliseconds to seconds, none of it shows.

## 2. Which runtime, which interface

| Runtime (task) | What runs in the pod | Interface | Readiness | Fit |
|---|---|---|---|---|
| `vllmserve-text`, `-speech`, `-pooling` (`+serve`) | vLLM, OpenAI-compatible HTTP on 8000 | `openai` | `httpGet: /health`, `models: [<served name>, <adapters>]` | **First to adopt** (decision D7 of the plan). Everything the engine serves is relayed, `/tokenize`, `/pooling`, `/score` and `/metrics` included |
| `sglangserve` (`+serve`) | SGLang, OpenAI-compatible HTTP on 30000 | `openai` | `httpGet: /health`, `models: [<served name>]` | Good: the same shape as vLLM, one command with `--host`, `--port` and `--served-model-name` |
| `teiserve` (`+serve`) | Text Embeddings Inference, HTTP on 3000 | `openai` | `httpGet: /health` | Good. `/v1/embeddings` is read for its model and its usage; the engine's own `/embed`, `/rerank` and `/predict` are relayed with route-level telemetry. No `models:` unless the engine is seen to list them |
| `ollamaserve` (`+serve`) | Ollama on 11434, started by a script of Core's that pulls the model and gives it an alias | `openai` | `models: [<alias>:latest]`, and a warm-up request | Good, with two things for Core to settle: the script names the server's port, and the engine lists a model by name and tag (section 4). The engine's own `/api/*` is relayed with route-level telemetry |
| `sklearnserve`, `mlflowserve` (`+serve`) | MLServer, Open Inference Protocol v2, REST on 8080 and gRPC on 8081 | `openinference` in front of a server | the protocol's own (`/v2/health/ready`), and `models: [<model_name>]` | Good. Validated against a real MLServer, REST and gRPC, with Triton's clients |
| `container` (`+serve`) | anything that listens | `http`; `websocket` or `extproc` when the container is one | a connection (a gRPC one for `extproc`), or `httpGet` when the run names a path | Good, as an option of the run: Core cannot know what the container speaks |
| `container` (`+deploy`) | a process without a Service | – | – | Nothing to put a gateway in front of |
| `container` (`+job`) | a process that runs to completion | `job` with a `command` workload | – | Possible, small gain: the exit code and a timeout Core has already. Not proposed now |
| `servicegraph` (`+serve`) | a service graph, HTTP on 8080, with a command Core writes | `http` | a connection | Possible, as a container with a known command is. Not looked at further |
| `kubeai-text`, `kubeai-speech` | pods of the KubeAI operator | – | – | **Not applicable.** Core creates a `Model` resource; the operator makes the pods and is itself the proxy in front of them |
| `huggingfaceserve` (`+serve`) | KServe's HuggingFace server | – | – | **Deprecated in Core: nothing is proposed for it.** While it exists it runs as it does today, without the gateway |

Not in this table, because the gateway is there already or is not what they need:

- `python`, `openinference`, `guardrail`, `hydra`: functions. See section 1.
- `tvm` (`+serve`): the model runs inside the gateway. Its image starts it.
- `dbt`, `kfp`, `hera`, `ray`, `flower-*`, and the `+build` and `+compile` tasks: they
  serve nothing, or were not looked at.

Sources for this table: the Java sources of `runtime-model-serve`, `runtime-kubeai`,
`runtime-container`, `runtime-servicegraph`, `runtime-tvm` and `runtime-python` on
Core's `main`, for the kinds, the commands, the ports, the images and the run fields.
No probe is defined there for any of these pods. That `huggingfaceserve` is deprecated
is Core's decision as given to this document: on `main` the runtime is still
registered, with nothing in the code that marks it. What an engine answers on which
route (`/health`, `/v1/models`) is from the engines' documentation and was not run
here, except for MLServer; section 7 says what was.

## 3. Two ways to place it

The gateway is one static binary. It can be the main process of the workload's container
(T1), or a container of its own in the same pod (T2). Either way the layer is the default
one, `digitalhub-serverless`, which has no wheels of the DigitalHub SDK: these runtimes do
not use it. The layer with the SDK, `digitalhub-serverless-sdk`, is for Python functions.

### T1: the gateway starts the engine

```
pod
└── container: the runtime's image, unchanged
    ├── /opt/dh  ← the layer image, mounted as a volume
    └── command: /opt/dh/bin/dhgateway run --config /etc/dh/dh-gateway.yaml
                 └── child: the engine's own command, bound to 127.0.0.1
```

- **For**: one container, as today. The exit code of the engine is the exit code of the
  container, so the pod shows why it ended. The engine's output is the container's log.
  Stop is ordered: the gateway finishes the calls in flight, then stops the engine.
- **Needs**: Core knows the engine's command, to move it into `workload.command`. That
  holds for every runtime Core starts itself. It does not hold for a `container`
  function without `spec.command`, whose command is the image's own.
- **Costs**: the layer volume in the pod, as Python functions on a custom image have
  today.

### T2: the gateway as a sidecar

```
pod
├── container: the workload, as it is, bound to 127.0.0.1 or to its usual port
└── container: the layer image; command: /opt/dh/bin/dhgateway run --config …
```

- **For**: nothing of the workload's container changes, command included. It is the only
  way for an image whose command Core does not know or must not replace.
- **Needs**: Core emits two containers; the Service targets the gateway's port.
- **Does not give**: the gateway cannot start, stop or restart the workload, does not
  carry its exit code, and does not see its output. Kubernetes restarts the workload's
  container; the gateway reports not ready meanwhile, answers calls itself with 502, and
  recovers.
- **Order**: at start the readiness gates cover it, in either order. At stop both
  containers get SIGTERM together, and calls in flight end well only if the workload
  finishes them. Declared as a native sidecar (an init container with
  `restartPolicy: Always`, Kubernetes 1.29 or later) the gateway starts first and stops
  last. In that case it must have **no `startupProbe`**: its startup waits for the
  workload, and Kubernetes starts the workload only after the sidecar's startup has
  passed. `readinessProbe` and `livenessProbe` are enough.
- **Exposure**: the workload stays reachable on its own port from inside the pod only if
  it binds the loopback. An image that binds `0.0.0.0` on a port the Service does not
  target is not exposed by the Service, but is reachable by pod IP: where that matters,
  a Unix socket on a shared `emptyDir` closes it.

### Which one

| Runtime | Proposed | Why |
|---|---|---|
| `vllmserve-*`, `sglangserve`, `teiserve`, `sklearnserve`, `mlflowserve` | T1 | Core writes the command already; one container; exit codes and logs as today |
| `ollamaserve` | T1 | the same, with Core's script as the command: the gateway stops the script and the server it started together |
| `container+serve` with `spec.command` | T1 | the same |
| `container+serve` without `spec.command` | T2 | the command is the image's |

Both are tested in this repository without Core: T1 with llama.cpp's server in its own
image and the gateway mounted into it, and with MLServer; T2 with two containers that
share a network namespace, over TCP and over a Unix socket
([test/sidecar](../../test/sidecar/README.md)).

## 4. What Core writes

One configuration file for each run, mounted where the gateway reads it
(`/etc/dh/dh-gateway.yaml`, or the path in `DH_CONFIG`). Its schema is
[dh-gateway.schema.json](../../pkg/config/dh-gateway.schema.json), and
`dhgateway validate --config <file>` checks a file without starting anything: Core's
tests can run it on what the builders generate.

**vLLM (T1).** The engine's command moves into the file, with its host and port set by
Core; the gateway takes the port the Service targets today.

```yaml
version: 1
name: my-llm
workload:
  kind: server
  command: ["python3", "-m", "vllm.entrypoints.openai.api_server",
            "--model", "/shared/model", "--served-model-name", "my-llm",
            "--host", "127.0.0.1", "--port", "8001"]
  http: http://127.0.0.1:8001
  readiness: {httpGet: /health, models: [my-llm]}
interfaces:
  - {kind: openai, port: 8000, provider: vllm}
```

The arguments of a run are merged over Core's own, `--host` and `--port` included, so
a user can set either today (decision 5 of section 8).

**SGLang and TEI (T1)** have the shape of vLLM: one command, with the address among
its arguments.

```yaml
version: 1
name: my-llm
workload:
  kind: server
  command: ["/opt/sglang/bin/sglang", "serve", "Qwen/Qwen2.5-0.5B-Instruct",
            "--host", "127.0.0.1", "--port", "30001", "--served-model-name", "my-llm"]
  http: http://127.0.0.1:30001
  readiness: {httpGet: /health, models: [my-llm]}
interfaces:
  - {kind: openai, port: 30000, provider: sglang}
```

```yaml
version: 1
name: my-embeddings
workload:
  kind: server
  command: ["text-embeddings-router", "--model-id", "BAAI/bge-small-en-v1.5",
            "--served-model-name", "my-embeddings", "--hostname", "127.0.0.1", "--port", "3001"]
  http: http://127.0.0.1:3001
  readiness: {httpGet: /health}
interfaces:
  - {kind: openai, port: 3000, provider: tei}
```

For SGLang, Core also sets `SGLANG_HOST_IP` and `SGLANG_PORT` in the environment, which
change with the arguments.

With an `openai` interface and no check named, the gateway asks for `GET /v1/models`, and
a run whose engine does not answer it never becomes ready: Core names `httpGet: /health`
for every engine that has the route. An engine started with an API key (`--api-key` of
vLLM) answers 401, which passes. `models:` asks for `GET /v1/models` as well, and wants
the names listed: it cannot be used with such an engine, since the gateway has no key to
send.

**Ollama (T1).** Core starts it with a script of its own, which starts the server,
waits for it, pulls the model, gives it the name of the run and then waits on the
server. The script becomes the command, as it is:

```yaml
version: 1
name: my-llm
workload:
  kind: server
  command: ["/shared/entrypoint.sh", "qwen2.5:0.5b", "my-llm"]
  http: http://127.0.0.1:11435
  readiness:
    models: ["my-llm:latest"]
    warmup:
      path: /v1/chat/completions
      body: {model: my-llm, messages: [{role: user, content: "hi"}], max_tokens: 1}
      timeout: 5m
interfaces:
  - {kind: openai, port: 11434, provider: ollama}
```

- The server listens before the model is pulled. `models:` holds the run back until
  the pull and the alias are done, which a connection would not.
- Ollama lists a model with its tag, and the gateway compares names as they are: the
  alias `my-llm` is listed as `my-llm:latest`. When the names differ the readiness
  detail says which were listed.
- A listed model is not in memory yet: it is loaded at the first request, and Core
  sets `OLLAMA_KEEP_ALIVE=-1` so that it stays. The warm-up makes that first request
  before the run is ready (decision D11 of the design).
- The address is in the environment, `OLLAMA_HOST`, which Core sets to
  `0.0.0.0:11434`; it becomes `127.0.0.1:11435` here. The script also names
  `127.0.0.1:11434` for its own calls to the server, and has to follow. Or the server
  keeps 11434 on the loopback and the Service targets another port of the gateway.

**MLServer (T1)**, for `sklearnserve` and `mlflowserve`. Core writes
`model-settings.json` into `/shared` and starts `mlserver start /shared/`. MLServer
takes its address from its settings and not from arguments, so Core sets it in the
environment of the container, which the gateway passes on to the engine it starts:

```yaml
env:
  - {name: MLSERVER_HOST, value: "127.0.0.1"}
  - {name: MLSERVER_HTTP_PORT, value: "8085"}
  - {name: MLSERVER_GRPC_PORT, value: "8086"}
  - {name: MLSERVER_METRICS_PORT, value: "8087"}
```

```yaml
version: 1
name: churn-model
workload:
  kind: server
  command: ["mlserver", "start", "/shared/"]
  http: http://127.0.0.1:8085
  grpc: 127.0.0.1:8086
  readiness: {models: [model]}
interfaces:
  - {kind: openinference, rest_port: 8080, grpc_port: 8081}
```

All four variables are needed. Left to its defaults, MLServer listens on every address,
on 8080 and 8081, which are the gateway's here, and serves its metrics on 8082, which is
the gateway's health port (checked with MLServer 1.7.1; Core's images have 1.6.0). A
`settings.json` beside the `model-settings.json` that Core writes sets the same things
and takes the place of the variables; this repository's test does it that way. The
name in `models:` is the `model_name` of the function, `model` when it has none.

`mlflowserve` installs the requirements of the model first: its command is a shell
line, `pip install -r /shared/model/requirements.txt && mlserver start /shared/`. That
line can stay as the command. It is better split, with the installation as the prepare
step: the run then says that it is installing, and a failure there ends the pod with
the exit code of a start that failed, 126, apart from that of the server.

```yaml
workload:
  kind: server
  prepare:
    command: ["pip", "install", "-r", "/shared/model/requirements.txt"]
  command: ["mlserver", "start", "/shared/"]
```

**A user's container (T2).** No command: the gateway connects to what the other
container serves.

```yaml
version: 1
name: dashboard
workload:
  kind: server
  http: http://127.0.0.1:8501
interfaces:
  - {kind: http, port: 8080}
```

The rest of what changes in the pod:

| | Change |
|---|---|
| Container command (T1) | `/opt/dh/bin/dhgateway run`, in place of the engine's |
| Engine address | `127.0.0.1` and an internal port, written by Core into the engine's arguments or environment. The Service's `target_port` stays what it is and is now the gateway's |
| Probes | `startupProbe`, `readinessProbe`, `livenessProbe` on `:8082` (`/startup`, `/ready`, `/live`); see T2 for the one exception |
| Telemetry | the standard `OTEL_*` variables on the gateway's container. Off when none is set |
| Resources (T2) | about 50 m CPU and 64 Mi for the sidecar at rest; CPU follows the traffic, at 0.13 ms for each small request |
| A directory to write to | only for a Python function with `preload: true`, which is not one of the runtimes of this proposal but is a pod Core writes too: the gateway makes a socket under `TMPDIR`, or `/tmp`. With a read-only root file system, an `emptyDir` mounted there |
| User arguments | unchanged. An argument that sets the engine's host or port would have to be refused, or rewritten, since Core now owns both |

What does not change: the images, how the model is fetched, the user and group of the
container (the gateway is a static binary and runs as any user), and `/metrics` of the
engine, which is relayed like any path.

## 5. What a run would say

No new field is needed to turn this on for the model servers: it can be how the runtime
builds its pod. Three things are worth a field, all optional:

| Field (name to be chosen by Core) | Meaning | Default |
|---|---|---|
| a switch on the run, or on the runtime's configuration | bypass the gateway (topology T3) | gateway on, once a runtime has adopted it |
| a warm-up request | one real request before the run is ready, for an engine that lists a model before it has loaded it | on for Ollama; off for vLLM, SGLang, TEI and MLServer |
| calls in flight, call timeout | `workload.maxInFlight`, `workload.timeout` | none: a model server queues and batches itself |

For `container+serve` the switch is the other way round, off by default: the user asks
for the gateway, and may name the path of a health check.

`vllmserve` runs have an `enable_telemetry` field today. With it, and with
`LLM_OTEL_ENDPOINT` set for Core, the engine is started with `--otlp-traces-endpoint`
and `--collect-detailed-traces all`: its own OpenTelemetry export. The two fit: the
gateway passes its span's context to the engine, whose spans then nest under it. The
gateway's own export is configured apart, with the `OTEL_*` variables of section 4;
whether the same field should turn both on is Core's to say.

## 6. Order of adoption

1. **vLLM**, behind a switch that is off by default, on one cluster with a GPU. It is
   the runtime with the most to gain (model names, token usage and time to first token
   in the telemetry) and the one the `openai` interface was written for.
2. **SGLang and TEI**, which have the shape of vLLM and need nothing of their own.
3. **MLServer runtimes** (`sklearnserve`, `mlflowserve`): validated here against a real
   MLServer already.
4. **Ollama**, once the port of its script is settled.
5. **`container+serve`**, as an option of the run.

This is the order of decision D7 of the plan for the OpenAI engines. The function
runtimes come before all of it (section 1), and `huggingfaceserve` is not in it.

Each step is done when the checks of section 7 pass on a cluster, with the gateway on
and off.

## 7. What is validated, and what is not

Validated in this repository, without Core:

- the `openai` interface with the official Python client, against a scripted server and
  against llama.cpp's server with a small model, directly and through the gateway;
- the `openinference` pass-through against MLServer, REST and gRPC, with Triton's
  clients;
- the sidecar topology, with the workload restarting under the gateway;
- a transparency suite that runs one client against a server directly and through the
  gateway and compares what it sees: bodies of any size, streams, trailers, upgrades,
  cancellation, deadlines, compression.

Not validated, and needed before step 1 is called done:

- **vLLM itself.** It needs a GPU host. The commands, the health route and the paths in
  section 2 are from reading, not from a run.
- **SGLang, TEI and Ollama.** None was run here. Their commands and ports are Core's,
  read from its sources; their health routes, whether each answers `/v1/models`, and
  the tag in the names Ollama lists are from their documentation. Each is to be seen
  on a first run before its `readiness` is fixed: the gateway's readiness detail names
  the check that does not pass, and the models that are listed.
- **Any run under Core on a cluster.** The examples of section 4 are checked by
  `dhgateway validate`: the six whole configurations, and the one of `mlflowserve`
  with its prepare step. The pods they belong to were not created by Core.
- **The pod manifest of the native sidecar** was written and not applied to a cluster.
- **The run fields of section 5** are a suggestion: they are Core's to name.

## 8. Decisions asked of Core

1. Adopt T1 for the model servers Core starts, and T2 for containers whose command it
   does not know (section 3)?
2. vLLM first, behind a switch, then SGLang and TEI (section 6)?
3. Ollama: does the script take the server's port from its environment, or does the
   Service target another port of the gateway (section 4)?
4. Is the gateway on by default for a runtime once it has adopted it, with a field to
   bypass it, or the other way round?
5. Who owns the engine's host and port when a user passes them as arguments? vLLM runs
   can set both today.
6. The function runtimes: when does Core's `main` move them from the Nuclio processor
   to the gateway (section 1)? The images this repository builds from phase 4 on have
   no processor.
