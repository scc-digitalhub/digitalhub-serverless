# The gateway as a sidecar

The gateway and its workload in two containers of one pod (topology T2 of the
[design](../../docs/design/serverless-gateway.md), section 6.11): for an image that
cannot take the layer volume or another command. The workload knows nothing of the
gateway. It listens on the loopback interface, which the containers of a pod share, or
on a Unix socket of a volume they both mount; the Service of the pod targets the port of
the gateway.

| File | |
|---|---|
| [pod.yaml](pod.yaml) | the pod and its Service, with the gateway as a native sidecar and the probes on its health port. It has no `startupProbe` for the gateway: as a native sidecar the gateway must be started before the engine is, and its `/startup` waits for the engine. The manifest has not been applied to a cluster yet |
| [dh-gateway.yaml](dh-gateway.yaml) | the configuration: a `server` workload without a `command` |
| [dh-gateway-socket.yaml](dh-gateway-socket.yaml) | the same over a Unix socket |
| [run.sh](run.sh), [Dockerfile](Dockerfile) | a test of it with two containers |

```bash
sh test/sidecar/run.sh        # or: make test-sidecar
```

The test builds two images from scratch, one with the gateway as the layer image has it
and one with a scripted engine of the OpenAI APIs, and runs them in one network
namespace, held by a third container as the pause container of a pod holds it. It checks
that:

- the gateway, started first, is live and not ready, says which gate it waits at, and
  keeps the port of its interface closed;
- once the engine is there the gateway is ready and a chat is answered through it;
- when the engine container restarts the gateway stays up and live, is not ready, and
  answers the calls itself with 502 and `X-DH-Gateway-Error: upstream`; it is ready again
  when the engine is back;
- SIGTERM ends the gateway with exit code 0;
- the same works with the engine on a Unix socket and no network at all.

What a sidecar does not give, compared with the gateway starting the workload itself: the
gateway does not start, stop or restart the workload, does not carry its exit code and
does not see its output. Kubernetes restarts the workload container; the readiness of
the pod, which is the gateway's, follows.
