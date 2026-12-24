# Review: phase 5, pass-through for `http`, `openai`, `openinference`

Reviewed on 2026-12-24 against [serverless-gateway.md](serverless-gateway.md), sections
6.5, 6.6.3, 6.6.6, 6.6.7, 6.7.1, 6.7.3, 6.8, 6.9, and the phase 5 checklist of section 9.

| Commit | Subject |
|---|---|
| `f3367b0` | phase 5 |
| `b44ef88` | content tracing and openai provider |

## Summary

Phase 5 delivers what its checklist says. The relay, the `openai` observers, the
`openinference` pass-through and the `server` workload are built as section 6.6.3
describes. The test suites in the repository pass, and the conformance suite and the
pass-through end-to-end tests run without skipping anything. The streaming JSON scanner,
the multipart scanner, the gRPC frame codec and the partial protobuf scan held up under
random and malformed input.

The defects that matter most are in the lifecycle of a managed server and at the edges
of the relay, not in its main path:

- **Process lifecycle (findings 1 and 2).** `Close` can leave a managed server running.
  Children of a server whose leader died are never killed, so with `restart: always` the
  new server can find its port or GPU still taken.
- **Readiness timing (findings 3 and 4).** `initTimeout` does not bound the warm-up
  request or the restart backoff. A gRPC-only server can become ready up to about two
  minutes after it starts listening, because of gRPC's default reconnect backoff.
- **Relay edges (findings 5 and 6).** An upgrade the gateway cannot complete reaches the
  client as an empty `200 OK`. A graceful shutdown cuts every upgraded connection
  (`/realtime`) at once instead of draining it.
- **Data change in `translate` (finding 7).** Non-UTF-8 `BYTES` tensors are sent with a
  base64 convention that only MLServer understands. Triton and KServe receive the base64
  text as the data, and nothing reports an error.
- **Sidecar manifest (finding 8).** As written, `test/sidecar/pod.yaml` would deadlock on
  a real cluster.

Findings 1–8 should be fixed before Core adopts the `server` workload. Findings 9–19 are
smaller defects in telemetry and validation, plus one flaky test suite. The remaining
items are low-severity issues and places where the code and section 6 disagree.

## What was checked

- `go vet` and `go test -race -count=1` over `./cmd/... ./pkg/... ./test/...`: they
  pass.
- `go test -v ./cmd/dhgateway/ ./test/conformance/`: every pass-through and content test
  runs. Only the two TVM tests are skipped, since this build has no `tvm` tag.
- `pytest test/openai` with the official client (`openai` 3.76.1): 27 or 28 of 28 pass,
  depending on the run (finding 19).
- `dhgateway validate` on configurations that pair a `server` workload with `rtsp`,
  `mjpeg` or `job`, and a `python` workload with `openai`. All are refused with 125 by
  the schema.
- One reviewer per package: `pkg/workload/server`, `pkg/iface/relay`, `pkg/iface/openai`,
  and `pkg/iface/openinference` with `pkg/pipeline/content.go`. Findings marked
  **reproduced** were shown with temporary tests that were then deleted. The others come
  from reading the code. The working tree is unchanged.
- Not run in this review: `test/sidecar/run.sh`, `test/openai/llamacpp/run.sh`,
  `test/openinference/mlserver/run.sh` (all need a container engine), the benchmarks,
  and vLLM, which the checklist still lists as open.

## Findings that should be fixed first

### 1. `Close` can leave a managed server running

**Where:** [server.go:360-374](../../pkg/workload/server/server.go#L360-L374) and the run
loop at [server.go:431-449](../../pkg/workload/server/server.go#L431-L449). Reproduced.

`Close` reads `s.process` under the lock and only then waits on `<-s.finished`. If `run`
starts a process between those two steps, nothing stops it. This happens in two ways:

- **First start.** `Close` is called before `run` has forked, for example on a SIGTERM
  during startup. `Close` sees `process == nil`, and `run` then starts the server anyway.
- **Restart.** The backoff `select` at
  [server.go:496-500](../../pkg/workload/server/server.go#L496-L500) may find both
  `<-s.stop` and `time.After(delay)` ready. Go then picks one at random, so a new
  process can start after `Close` has taken the old one.

A temporary test that calls `Close` once `s.started` is true found the child alive in 20
runs out of 20. When the gateway is PID 1 the container takes the child down with it.
When it is not, as in a pod with `shareProcessNamespace`, the child is orphaned.

**Suggested fix:** in `Close`, read `s.process` after `<-s.finished`. In `run`, check
`s.stopping()` just before `supervisor.Start`.

### 2. Children of an exited managed server are never killed

**Where:** exit handling at [server.go:470-490](../../pkg/workload/server/server.go#L470-L490),
and `supervisor.Process.Stop`, which returns early once the leader has exited. The early
return was there before this change. Reproduced.

Reproduced with the command `sh -c 'sleep 30 & echo $! >> pidfile; exit 3'`. The
`sleep` processes were still alive after `Close`, both with `restart: always` and with
`restart: never` (the `ExitError` path). This matters for an engine whose leader is
OOM-killed while its workers survive, as uvicorn or vLLM workers can. The workers still
hold the port and the GPU memory. With `restart: always`, the new server then fails to
bind, which becomes a restart loop and ends in "not live".

**Suggested fix:** after `process.Done()`, send SIGKILL to the process group before a
restart and on the exit paths. Alternatively, make `Stop` always kill the group, even
when the leader has already exited.

### 3. `initTimeout` does not bound the warm-up request or the restart backoff

**Where:** [server.go:563-578](../../pkg/workload/server/server.go#L563-L578),
[server.go:632-644](../../pkg/workload/server/server.go#L632-L644) and
[readiness.go:254-261](../../pkg/workload/server/readiness.go#L254-L261). Reproduced.

Only the `select` in `serve` sees the deadline. The warm-up request runs with a context
that ignores it and is bounded only by `warmup.timeout`, which defaults to 5 min. In the
reproduction, `/warm` hung with `initTimeout: 200ms` and `warmup.timeout: 3s`, and `Start`
returned `NotReadyError` after 3.0 s instead of 0.2 s. With the defaults, a hung warm-up
is given up after 5 min whatever `initTimeout` says. The same cause has three further
effects:

- A check that takes longer than `period` leaves both the ticker and the deadline ready.
  The random `select` can then run another round, more than once.
- With `restart: always`, a deadline that passes during the backoff sleep (up to 30 s) is
  noticed only when the next `serve` starts.
- When `supervisor.Start` fails on a restart before the server was ever ready, `serve`
  is not entered and the deadline is not checked at all.

Section 6.6.7 says `initTimeout` "bounds the first wait for the server".

**Suggested fix:** until the first readiness, derive the context of each life with
`context.WithDeadline`, so that the deadline cancels the warm-up. Also watch the deadline
in the backoff `select` of `run`.

### 4. gRPC reconnect backoff delays readiness, and gRPC relaying, by up to two minutes

**Where:** [server.go:258-262](../../pkg/workload/server/server.go#L258-L262). The
delay of readiness was reproduced; the effect on the relay was found by reading.

`grpc.NewClient` is built with the default connect parameters: a 1 s backoff, multiplied
by 1.6 on each failure, up to 120 s. Nothing calls `ResetConnectBackoff`. A managed
server counts as connected from the moment its process starts, so `ServerReady` is sent
every period while the model loads and the port is still closed, and the backoff keeps
growing. In the reproduction, a gRPC-only Open Inference server started listening after
120 s, and the gateway became ready 66 s after that.

The relay uses the same `s.conn`. After an external sidecar restarts, the connection can
stay in `TRANSIENT_FAILURE` while HTTP checks already report the gateway ready. Relayed
gRPC calls then get `UNAVAILABLE`.

**Suggested fix:** pass `grpc.WithConnectParams` with `Backoff.MaxDelay` near the
readiness period. Also call `s.conn.ResetConnectBackoff()` when a check fails, or when a
TCP connect to the port succeeds.

### 5. An upgrade the gateway cannot complete reaches the client as an empty `200 OK`

**Where:** [relay/http.go:203-205](../../pkg/iface/relay/http.go#L203-L205) and
[relay/http.go:470-472](../../pkg/iface/relay/http.go#L470-L472). Reproduced.

`ModifyResponse` sets `current.upgraded = true` on any 101. `ReverseProxy` calls it
before `handleUpgradeResponse`, which can still fail: the protocol differs from the one
asked for, the body is not writable, or the hijack fails. In that case the status is
forced to 101 and `relay()` takes the branch for an answer from the workload, so nothing
is written and net/http sends an empty 200. In the reproduction, the client asked for
`websocket` and the workload switched to `h2c`. The client got `200 ""` with no
`X-DH-Gateway-Error`, while the span recorded status 101 and `dh.gateway.error=upstream`.

**Suggested fix:** count the call as upgraded only when the hijack succeeded (`current.err
== nil`), or clear `upgraded` in the `ErrorHandler`. The client should get 502 with
`X-DH-Gateway-Error: upstream`.

### 6. A graceful shutdown cuts upgraded connections at once

**Where:** [relay/http.go:278-291](../../pkg/iface/relay/http.go#L278-L291). Reproduced.

`http.Server.Shutdown` does not track hijacked connections. It returns once the ordinary
requests are done, and `h.cut()` then runs unconditionally. With one WebSocket open and a
5 s shutdown context, the connection closed after 0.3 ms. The inline comment says this is
deliberate. It contradicts the doc comment of the function ("waits … until ctx is done;
then it cuts what is left") and the drain of section 6.8. The effect is that every
`/realtime` session is dropped on every rollout. The current test checks only that the
cut does not come late.

**Suggested fix:** count the active upgraded relays with a `WaitGroup` and wait for them,
or for `ctx`, before `h.cut()`. If the immediate cut is what is wanted, say so in the doc
comment and in section 6.8.

### 7. `translate` changes non-UTF-8 `BYTES` tensors for servers other than MLServer

**Where:** [translate.go:240-244](../../pkg/iface/openinference/translate.go#L240-L244),
through `Serialize` and `bytesToJSONStrings`. What the gateway sends was reproduced; how
each server reacts was found by reading.

`ModelInfer` reuses the conversion written for functions. When any element of a `BYTES`
tensor is not valid UTF-8, every element is base64-encoded and the tensor gets the
parameter `"content_type": "base64"`. A JPEG sent in `bytes_contents` reaches the
workload as follows:

```json
{"name":"img","datatype":"BYTES","parameters":{"content_type":"base64"},"data":["/9j/4A=="]}
```

MLServer decodes this marker, which is why the MLServer scenario passes. Triton and the
KServe Python server do not, so the model receives the base64 text in place of the image,
and nothing reports an error. Section 6.6.3 says only "existing gRPC ⇄ REST conversion".

**Suggested fix:** send such tensors with the binary-data extension, or refuse them with
`INVALID_ARGUMENT`. At the least, state in section 6.6.3 that `translate` needs a server
that understands `content_type: base64`.

### 8. The sidecar pod manifest would deadlock on a cluster

**Where:** [test/sidecar/pod.yaml:24](../../test/sidecar/pod.yaml#L24). Found by reading
it against the Kubernetes rules for sidecars.

The gateway is declared as a native sidecar, that is, an init container with
`restartPolicy: Always`, and it has a `startupProbe`. Kubernetes starts the main
containers only after the startup probe of such a sidecar has passed. The gateway's
`/startup` passes only once the engine is ready, and the engine is a main container that
waits for the gateway. The probe fails after 300 × 2 s and the gateway is restarted, over
and over, while the engine never starts. The checklist notes that the manifest "has not
been applied to a cluster". It is still the template that section 6.11 points Core to.

**Suggested fix:** remove the `startupProbe` from the gateway in this layout and keep
`readinessProbe: /ready`, or point the startup probe at `/live`. Then apply the manifest
once on a cluster (kind will do) before Core copies it.

## Other defects

### 9. A body over `maxBodySize` after the answer has begun is reported as `upstream`

**Where:** `failure` at [relay/http.go:508-527](../../pkg/iface/relay/http.go#L508-L527).
Reproduced.

The `MaxBytesError` is seen only through `relayErr`, which the `ErrorHandler` sets, and
that happens only before the head of the answer. Because the relay is full duplex, a
workload may already have answered. The limit then aborts the call, `relayErr` stays
nil, and the call is classified as `upstream`. In the reproduction (`maxBodySize: 1024`,
an echo workload that flushes 200 at once, a chunked 4000-byte upload), the client got
200, 1024 bytes and an unexpected EOF. The span and `dh.gateway.rejected` said
`upstream`, so the workload was blamed for a client error.

**Suggested fix:** set a flag on the `relayed` state when the limit is hit, and check it
first in `failure()`.

### 10. Calls refused before relaying are missing from the GenAI metrics

**Where:** [relay/http.go:450-482](../../pkg/iface/relay/http.go#L450-L482) and
[openai/server.go:156](../../pkg/iface/openai/server.go#L156). Reproduced.

`Exchange.Done` runs only inside the `Pipeline.Stream` callback. `Gateway.Stream` returns
before calling it when `enter` or `admit` refuses the call. A call refused as `busy`, as a
queue `timeout` or at `shutdown` gets the OpenAI-shaped 503, but no point in
`gen_ai.server.request.duration`. With `MaxInFlight=1` and two calls, `Done` ran once.
Section 6.7.1 says the metrics carry `error.type` with the reason of a gateway error.

**Suggested fix:** when `fn` never ran, call `exchange.Done` from `relay()` after
`Stream` returns, with status 0 and the error. Otherwise, document that `Done` covers
admitted calls only.

### 11. Time to first token on `/responses` streams is taken at `response.created`

**Where:** [openai/observe.go:250-253](../../pkg/iface/openai/observe.go#L250-L253).
Reproduced with a fake clock.

`firstData` is set on the first `data:` line of any kind. A `/responses` stream sends
`response.created` and `response.in_progress` before prefill. The time to first token
therefore comes out near zero, and `time_per_output_token`, computed as
`(duration - firstData) / (output - 1)`, takes in the whole prefill. Engines that send a
role-only chat chunk first have the same effect, to a lesser degree.

**Suggested fix:** for typed streams, start the clock at the first `*.delta` event. For
chat, optionally skip chunks whose delta has no content.

### 12. A JSON `null` in the request becomes a value on the span

**Where:** [openai/observe.go:83-101](../../pkg/iface/openai/observe.go#L83-L101).
Reproduced.

`json.Unmarshal("null", &x)` returns no error and leaves the zero value. A request with
`"stream": null, "max_tokens": null, "temperature": null` gives `stream=false`,
`max_tokens=0` and `temperature=0`, and the last one suggests greedy decoding. Section
6.7.1 says that what cannot be read is left unset.

**Suggested fix:** ignore raw values equal to `null`, or unmarshal into pointers.

### 13. Usage is lost without a trace when the last stream event is over 256 KiB

**Where:** [openai/sse.go:10](../../pkg/iface/openai/sse.go#L10) and
[openai/sse.go:25-47](../../pkg/iface/openai/sse.go#L25-L47). Reproduced.

`response.completed` carries the whole response: all output text, `instructions` and
`tools`. `image_generation.completed` carries the image in base64. Lines over
`maxEventLine` are dropped. A `response.completed` of 300 KiB loses its token usage, and
`dh.gateway.observe.skipped` is not incremented.

**Suggested fix:** keep feeding a line that is too long to the streaming JSON scanner,
for `response.usage`, `usage`, `model` and `id`. At the least, count it in
`dh.gateway.observe.skipped` with a `too_long` reason.

### 14. `validate: true` on gRPC copies and decodes messages of any size

**Where:** [passthrough.go:314-326](../../pkg/iface/openinference/passthrough.go#L314-L326),
with `MaxRecvMsgSize(math.MaxInt32)` in [relay/grpc.go:92](../../pkg/iface/relay/grpc.go#L92).
Found by reading.

With `Whole: true` the message is copied whole, then `proto.Unmarshal` copies its bytes
fields, and the conversion decodes raw contents into typed slices. That is three to four
times the size of the message, and the relay accepts messages of up to 2 GiB. The REST
check refuses bodies over 512 MiB (`maxCheckedBody`); the gRPC check has no bound.

**Suggested fix:** refuse messages over `maxCheckedBody` with `RESOURCE_EXHAUSTED` before
copying, and unmarshal from the payload without the extra copy.

### 15. `validate: true` refuses Triton shared-memory requests

**Where:** `checkREST` at [passthrough.go:270-298](../../pkg/iface/openinference/passthrough.go#L270-L298),
and the gRPC check. Reproduced over REST and gRPC.

An input that names `shared_memory_region` in its parameters carries no data. REST gets
400 ("holds 3 elements but 0 were provided"), gRPC gets `InvalidArgument` ("no contents
and no raw_input_contents"). The binary-data extension is passed through, but this
extension is not, though a sidecar on the same host is where it would be used.

**Suggested fix:** skip such inputs, and their raw-contents count, in the check. Document
which extensions `validate` passes through.

### 16. `validate: true` refuses compressed REST bodies

**Where:** [passthrough.go:278-291](../../pkg/iface/openinference/passthrough.go#L278-L291).
Reproduced.

`checkREST` parses the bytes as JSON without looking at `Content-Encoding`. A gzip body,
which Triton accepts, gets 400. Section 6.6.3 says the relay does not decompress.

**Suggested fix:** pass the request through unchecked when `Content-Encoding` is set and
is not `identity`, as is done for `Inference-Header-Content-Length`.

### 17. `translate` collapses `.`, `..` and empty model names in the REST path

**Where:** [translate.go:57-63](../../pkg/iface/openinference/translate.go#L57-L63) and
[translate.go:94](../../pkg/iface/openinference/translate.go#L94). Reproduced.

`url.PathEscape` leaves `.` and `..` as they are, and `URL.JoinPath` cleans the path:

| Call | Model name | Request sent to the workload |
|---|---|---|
| `ModelInfer` | `..` | `POST /v2/infer` |
| `ModelInfer` | `.` or empty | `POST /v2/models/infer` |
| `ModelMetadata` | `..` | `GET /v2`, whose server metadata is answered as model metadata, with OK |
| `ModelReady` | empty | `GET /v2/models/ready`, the metadata of a model named `ready` |

**Suggested fix:** refuse an empty, `.` or `..` name or version with `INVALID_ARGUMENT`,
or set `Path` and `RawPath` directly instead of using `JoinPath`.

### 18. A single failed dial to an external server counts as a restart

**Where:** [server.go:580-598](../../pkg/workload/server/server.go#L580-L598). Found by
reading.

Once connected, any `connect` error immediately does three things: the server is marked
not ready, `started` and `initialized` fail, and `warm` is reset, so the warm-up is sent
again. This includes a dial timeout when the accept backlog is full under load. It
follows the wording of section 6.6.7, but it ignores `failureThreshold`, and the warm-up
can cost an inference each time.

**Suggested fix:** take only a refused connection, or several dial failures in a row,
as a restart. Count timeouts against `failureThreshold`.

### 19. The `test/openai` suite is flaky

**Where:** [openaitest/mock.go:102-122](../../pkg/iface/openai/openaitest/mock.go#L102-L122)
and `received` in [test_conformance.py:134-142](../../test/openai/test_conformance.py#L134-L142).
Reproduced: 2 failures in 6 runs, in different tests each time
(`test_chat_with_more_than_text[a document]` and `test_responses_with_an_image`).

The mock keeps the body and headers of the last request it served. The gateway of the
stack checks `GET /v1/models` every 100 ms (`readiness: {models: [...], period: 100ms}`
in `conftest.py`), and each check replaces the last body with an empty one (sha256
`e3b0…`, 0 bytes). A test that reads `stack.stats()` just after a check compares against
that. `last_headers` in `test_conformance.py:358` can fail the same way. CI runs this
suite in `gateway-tests.yml`.

**Suggested fix:** have the mock skip `GET /models` from the request it records. It
already skips `/health`. Alternatively, have the mock record by a request id header, or
give the stack a readiness period of several seconds.

## Low severity

- **The request observer can be written after the call ends.**
  [relay/http.go:328-339](../../pkg/iface/relay/http.go#L328-L339). The transport reads the
  request body in its own goroutine, which can still run when the workload answered
  without reading it all. `-race` showed a lock-free test observer written after
  `Attributes()`. The real observers take a mutex, so the only effect today is that
  request sizes can be counted short. The `RequestObserver` contract should say that
  observers must be safe for concurrent use.
- **A panic in interface code is reported as `upstream` and not logged.**
  [relay/http.go:467](../../pkg/iface/relay/http.go#L467),
  [relay/http.go:484-503](../../pkg/iface/relay/http.go#L484-L503). A panic in
  `Exchange.Response` or an observer constructor, before the head is written, becomes a
  502 `upstream`. A gateway bug then looks like a workload failure. Re-panic, or log any
  `abort` other than `http.ErrAbortHandler`.
- **Headers listed in `Connection` are forwarded anyway.**
  [relay/http.go:178-189](../../pkg/iface/relay/http.go#L178-L189). `Rewrite` copies
  `Forwarded` and `X-Forwarded-*` from `In`, after ReverseProxy removed the hop-by-hop
  headers from `Out`, against RFC 9110 section 7.6.1.
- **A shutdown can be recorded as a client cancel.** After `GracefulStop` times out, the
  gRPC relay records "client cancelled" ([relay/grpc.go:427](../../pkg/iface/relay/grpc.go#L427)).
  The HTTP `failure()` checks the request context before its own, so it can answer 499 in
  place of `shutdown`.
- **The JSON response scanner allocates for every value down to depth 4.**
  [openai/jsonscan.go:232-267](../../pkg/iface/openai/jsonscan.go#L232-L267). `path()`
  builds a string for each value, and every float of an embedding is at depth 4. An
  embeddings answer of 200 × 1536 floats (3.3 MB) takes 17 ms and 616k allocations, about
  190 MB/s, on the relay's read path. Compute the path only when the key changes, or skip
  values under keys that no wanted path starts with.
- **The response model bounds cardinality only if the engine checks the model name.**
  [openai/server.go:176-181](../../pkg/iface/openai/server.go#L176-L181). Not verified:
  llama.cpp's server and Ollama's OpenAI endpoint are believed to echo the requested
  model. If so, `gen_ai.response.model`, and the span name, are chosen by the client on
  those engines. The llama.cpp check always sends the same name. Try a random name there.
  If it is echoed, cap the number of distinct values per interface.
- **`readiness.httpGet` with a query is escaped.**
  [readiness.go:151](../../pkg/workload/server/readiness.go#L151): `JoinPath` turns
  `/health?verbose=1` into `/health%3Fverbose=1`. The warm-up path keeps its query, so do
  the same here, or refuse `?` in the schema.
- **A capture that only counts can report an empty, truncated body.**
  [pipeline/content.go:116-158](../../pkg/pipeline/content.go#L116-L158). `newCapture`
  decides that a body is binary from its content type only. `application/grpc+json`
  counts as text, and an empty type is left undecided. A gRPC call with the `json`
  subtype then gets `dh.request.body=""` and `truncated=true`, instead of
  `omitted=binary` as section 6.5 says.
- **Compressed requests and split events are not counted as skipped.** A request with
  `Content-Encoding` is scanned as compressed bytes and gives nothing, without
  incrementing `dh.gateway.observe.skipped`. SSE events whose JSON spans several `data:`
  lines give nothing either. Servers of the OpenAI API do not send them in practice.
- **`translate` cuts answers over 512 MiB without saying so.**
  [translate.go:125](../../pkg/iface/openinference/translate.go#L125) reads through
  `io.LimitReader(maxCheckedBody)`, so the client gets `INTERNAL` "invalid answer" in place
  of a size error.
- **Two requests are not validated.** A model name with `%2F`
  (`/v2/models/a%2Fb/infer`) matches no route template, and any client can send an
  `Inference-Header-Content-Length` header. Both skip `validate`. The second is
  documented, the first is not.

## Where the code and the design disagree

Each of these needs a choice: change the code, or change section 6.

| Section | Design | Code |
|---|---|---|
| 6.6.3, table | gRPC: the gateway reads `model_name`, `model_version` and `id`. | `leadingStrings(message, 2)` in [passthrough.go:316](../../pkg/iface/openinference/passthrough.go#L316) reads only fields 1 and 2; `id` is never read. |
| 6.6.3, gRPC relay | Only `user-agent` and compression are not carried over. | `forwarded()` in [relay/grpc.go:198-207](../../pkg/iface/relay/grpc.go#L198-L207) also drops `:authority` and every `grpc-*` key, including `grpc-trace-bin` and `grpc-previous-rpc-attempts`. The HTTP relay keeps `Host`. |
| 6.6.3, refusals | `Exchange.Before` and `GRPCCall.First` imply the workload is not asked. | `NewStream` at [relay/grpc.go:291](../../pkg/iface/relay/grpc.go#L291) runs before `First`: the workload sees a stream open and then get cancelled. |
| 6.5, capture | The messages of a gRPC call are counted, not kept. | With `translate`, [translate.go:84-92](../../pkg/iface/openinference/translate.go#L84-L92) keeps the JSON of the REST request and answer, tensor data included. This looks intended; the section should say so. |
| 6.6.7, restarts | "With `restart: always` the gates fail while it is started again." | Before the first readiness they go back to `pending` ([server.go:483-486](../../pkg/workload/server/server.go#L483-L486)). An external server that drops before its first readiness gets `failed`, then `pending` on the next tick, so the gate flaps. |
| 6.6.7, `models` | A `models` check without names is reported as `skipped`. | Nothing is reported: the check is left out. |
| 6.6.7, `grpc` | — | `readiness.grpc: true` with an `openai` interface is silently ignored. `httpGet` and `models` are refused when they do not fit, so this could be too. |
| 6.6.7, warm-up | — | `workload.warm` stays `passed` during the restart backoff, up to 30 s, while `started` and `initialized` have failed. Cosmetic. |
| 6.8, drain | Calls in flight are waited for, up to `drainTimeout`. | Upgraded connections are cut at once (finding 6). |
| 6.6.7, `initTimeout` | It bounds the first wait for the server. | Not during the warm-up request or the backoff (finding 3). |

## Operational notes

- **Capture and sampling.** On the stream path, capture allocates even when the span is
  not recorded, while the event path checks `span.IsRecording()` first. This costs
  memory only.
- **Span sizes.** With `OTEL_TRACING_CONTENT_MAX_BYTES` at its 1 MiB maximum, a default
  batch of 512 spans can exceed a collector's default gRPC receive limit of 4 MiB, and the
  whole batch is lost. Say so next to the variable in the README.

## Checked and found correct

- **`main.go` wiring.** The configuration checks of `supported()`:
  - a relayed interface needs `workload.http`;
  - `openinference` with `translate`, `validate`, `enable_rest` and `enable_grpc` is
    checked against `workload.http` and `workload.grpc`;
  - `extproc` and `websocket` in front of a server are refused as phase 6;
  - `validate` runs the same checks.

  `DH_UPSTREAM` behaves as section 6.9 says, `allowRemote` included. The exit codes of a
  server are those of section 6.6.7 (0 becomes 1, `NotReadyError` becomes 126). Content
  capture is off unless asked for, and off without a trace exporter. A bad size falls
  back to 8 KiB, and a warning is logged when capture is on.
- **Relay.** It covers:
  - `X-Forwarded-For` for IPv6 and for several earlier lines;
  - the raw query and `Host`;
  - request trailers, and flushing;
  - the trailers-only gRPC status, which is held back;
  - full duplex over HTTP/1.1, and the 413 that comes before the workload is asked;
  - 499 for a client that left;
  - h2c chosen by content type, with grpc-web excluded;
  - the ownership of buffers in the frame codec, without a double free;
  - `-bin` metadata, deadlines, status details, and the half-close.
- **`openai`.**
  - The JSON scanner keeps its escape and string state across pieces and skips deep
    values. Its captures are bounded, and its random and fuzz tests cover piece
    boundaries.
  - SSE lines may be split anywhere, end in CRLF, or be `[DONE]`.
  - Multipart finds a delimiter split across pieces, a quoted boundary, and the `model`
    field before or after the file.
  - Operations are matched by suffix with `/chat/completions` checked first, and the
    method is checked.
  - Compressed answers are skipped and counted.
  - `error.type` is set, and slices are copied without aliasing.
  - `gen_ai.provider.name` is set only when configured.
- **`openinference`.**
  - `leadingStrings` survived 200k random inputs without a panic or an out-of-bounds
    slice.
  - REST route templates are matched, and the body is read once for `validate`.
  - `translate` turns metadata into headers, except `-bin`, `grpc-*` and pseudo-headers.
  - HTTP statuses map to gRPC codes, and INT64, UINT64 and FP16 keep their values.
  - Raw contents come back raw when they were sent raw.
- **`server`.**
  - Unix socket and TCP addresses are parsed, and `allowRemote` admits no non-local
    address (`0.0.0.0`, `127.1` and hexadecimal forms were tried).
  - The backoff runs 1, 2, 4, 8, 16, then 30 s. "Not live" comes after five restarts in a
    row that failed.
  - `failureThreshold` counts consecutive failures, and the gates pass in order.
  - The warm-up carries `X-DH-Warmup: 1`.
  - No goroutine of a life outlives it.
