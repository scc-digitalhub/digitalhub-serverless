<!--
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
-->

# Review: phase 1 of the serverless gateway

| | |
|---|---|
| Commit | `b0076b2` "Phase 1: core" (branch `refactor`) |
| Reviewed against | [serverless-gateway.md](serverless-gateway.md): section 9, phase 1, and sections 4 and 6.4–6.10 |
| Date | 2026-12-22 |

## 1. Summary

The implementation follows the design closely, and the phase 1 checklist reflects what
was done. These parts match the design:

- the exit codes of section 4.4;
- the five readiness gates and the `/startup`, `/ready` and `/live` endpoints;
- the `X-DH-Gateway-Error` header;
- the support matrix, encoded in the schema;
- the prepare step and its `DH_PREPARE_ENV` file;
- the relocatable layer.

The review found three defects that should be fixed before the Core dev-cluster item of
phase 1 (section 3). It also found several smaller gaps (section 4) and two broken tests
(section 5).

## 2. Test results

| Suite | Result |
|---|---|
| `go test -race` on `pkg/core`, `pkg/pipeline`, `pkg/obs`, `pkg/supervisor`, `pkg/workload/worker`, `pkg/iface/http` | pass |
| `go test -race ./cmd/dhgateway` | **fail**: data race in the test harness (section 5) |
| `go test ./pkg/config` | **flaky**: 4 failures in 20 runs (section 5) |
| `pytest py/tests` | 62 passed |
| `go test ./test/behaviour -target=gateway` | pass |

## 3. Defects

### 3.1 `queueTimeout` does not bound the wait for a worker

The pipeline's semaphore bounds only admission
([gateway.go:181](../../pkg/pipeline/gateway.go#L181)). After admission,
`Pool.acquire` waits for a free worker with no limit except the call's context
([pool.go:538-565](../../pkg/workload/worker/pool.go#L538-L565)). Section 6.5 says
waiting is bounded by `queueTimeout`, then `ErrBusy`.

**Reproduced.** A test used one worker running a plain handler, which ignores `cancel`.
The client gave up on a 4 s call after 200 ms. The next call, with `queueTimeout: 500ms`,
waited 3.8 s and succeeded. It should have been rejected with 503 after 500 ms.

The same wait happens in these cases:

- abandoned calls to plain handlers (W18): the admission slot is released, but the
  worker stays busy;
- a worker that is restarting or still running `init_context`;
- every worker down: requests hang until the client gives up, because there is no
  per-call timeout by default.

**Fix.** Make `acquire` respect the queue deadline and return `ErrBusy` when it passes,
for example by passing the deadline in through the context.

### 3.2 An async job runs `init_context` and the handler on two event loops

[job.py:61-76](../../py/dhserverless/job.py#L61-L76) calls `asyncio.run` once for
`init_context` and again for the handler.

**Reproduced.** In a probe, the handler's loop was not the loop `init_context` ran on,
and that first loop was already closed. Anything created in an async `init_context`
that is tied to its loop fails in the handler. Examples are an aiohttp session, a
connection pool, or a queue the handler has to wait on.

The service worker uses one loop for both
([worker.py:156-159](../../py/dhserverless/worker.py#L156-L159)), so the same function
behaves differently as a job and as a service.

**Fix.** Create one loop and run both calls on it with `run_until_complete`.

### 3.3 Orphan reaping can collect the gateway's own children (Linux)

Found by reading the code; it has not been run, as the plan already notes.

[process.go:68-73](../../pkg/supervisor/process.go#L68-L73) records a pid in `started`
only after `cmd.Start` returns. A child that exits before that point looks like an
orphan to [subreaper_linux.go:36-51](../../pkg/supervisor/subreaper_linux.go#L36-L51),
which collects it. Examples are a fast `command` job or a prepare step that fails at
once. `cmd.Wait` then fails, and the job exits with 1 ("could not be run") instead of
the command's own exit code.

There is also a second problem. `reapOrphans` stops as soon as the first exited child it
finds is one of the gateway's own. Other exited orphans stay as zombies until the next
SIGCHLD, and signals that arrive together are delivered once.

**Fix.** Preferably, have a single loop do all the waiting and hand exit statuses to
their owners by pid. At a minimum, hold one lock across start-and-record and across the
reaper's check-and-collect.

## 4. Smaller issues

| Issue | Where | Suggested change |
|---|---|---|
| Body size is not checked against the frame limit. `maxBodySize: 200Mi` passes `validate`, but the 64 MiB frame limit is never checked when sending. A request body over the limit makes the Python worker exit. A response over the limit gets the worker killed, and every call in flight on it fails with 502. | [pool.go:250-253](../../pkg/workload/worker/pool.go#L250-L253), [worker.py:46-53](../../py/dhserverless/worker.py#L46-L53) | Cap `maxBodySize` in validation. Check the size before writing a frame on both sides; the worker sends an `error` frame instead. |
| `worker.conn` is written under `Pool.mu` but read in `send` under `writeMu` only. With the immediate first restart, `Invoke` can send an event on the new connection before `hello`. `watch` also checks `closed` and then calls `launch` in two steps, so a worker can start after `Close` has passed it by. | [pool.go:214](../../pkg/workload/worker/pool.go#L214), [pool.go:236-240](../../pkg/workload/worker/pool.go#L236-L240), [pool.go:442-454](../../pkg/workload/worker/pool.go#L442-L454) | Track the incarnation of each worker, or set `conn` and send under the same lock. Check `closed` inside `launch`, under the lock. |
| `workload.started` passes as soon as the start goroutine is launched, before any process exists. Section 6.6.7 says it passes when the process is running. | [main.go:287-288](../../cmd/dhgateway/main.go#L287-L288) | Set the gate from the pool once every process has started. |
| `DH_METRICS_PROMETHEUS` is not implemented. Section 6.10 (decision D10) promises it; only `metrics.prometheus` works. | [load.go](../../pkg/config/load.go) | Add it to the environment overrides. |
| `log.level` from the configuration does not reach the Python workers, which read only `DH_LOG_LEVEL`. | [types.py:28](../../py/dhserverless/types.py#L28) | Pass the level to the workers in their environment. |
| The worker leaves with `os._exit`, which skips `atexit`. A function's own OTel span processor or log handlers are not flushed when the worker stops. | [worker.py:422](../../py/dhserverless/worker.py#L422) | Run the `atexit` handlers before `os._exit`, or exit normally once the handler threads are done. |

## 5. Tests

- **Data race in the e2e harness.** The gateway's output goes into a `bytes.Buffer`
  that the test reads while the child process is still writing to it
  ([e2e_test.go:94](../../cmd/dhgateway/e2e_test.go#L94), read at line 243). The race
  detector fails `TestServiceLifecycle`. Wrap the buffer in a writer guarded by a mutex.
- **Flaky config test.** [load_test.go:98](../../pkg/config/load_test.go#L98) expects
  the three disallowed properties in a fixed order, which the validator does not
  guarantee. Check for each name separately.
- **No unit tests for two packages.** `pkg/iface/job` and `pkg/workload/command` are
  covered only by the e2e tests.
- **The async gain is not measured.** The phase 1 table benchmarks the async handler
  with `concurrency` 1. Section 10 asks for `concurrency` 32, the case the async path
  exists for.

## 6. Recommendation

- Fix 3.1 and 3.2, and the two broken tests, before the Core dev-cluster item of
  phase 1.
- Fix 3.3 before the Linux images are used for jobs.
- The items of section 4 can be done in phase 1 or carried into phase 2.
