# A real model server behind the gateway

[MLServer](https://github.com/SeldonIO/MLServer), a model server of the Open Inference
protocol, started by the gateway (a `server` workload with a `command`) and reached
through the `openinference` interface, which relays REST and gRPC to it.

```bash
python -m venv /tmp/mlserver && /tmp/mlserver/bin/pip install mlserver
MLSERVER=/tmp/mlserver/bin/mlserver PYTHON=venv/bin/python sh test/openinference/mlserver/run.sh
```

`PYTHON` needs the packages of
[../integration/requirements.txt](../integration/requirements.txt). The model,
[model/models.py](model/models.py), gives its inputs back as outputs.

The gateway is ready when MLServer says it is and that the model is loaded
(`readiness.models`). Then the same requests are sent to MLServer directly and through
the gateway, and the answers compared byte for byte:

- REST: inference with and without a version, an error of the model, an unknown model,
  the metadata of the model and of the server, liveness and readiness, and two routes
  that are MLServer's own (`/v2/repository/index`, `/v2/docs`);
- gRPC: `ModelInfer` with raw contents, the five other calls of the service, and the
  status of an unknown model;
- Triton's gRPC and HTTP clients, through the gateway.

At the end the gateway is sent SIGTERM: it stops MLServer and exits with 0.

It is not run in CI: MLServer brings a few hundred megabytes of packages.
