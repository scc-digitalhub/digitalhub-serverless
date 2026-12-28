# Integration Tests

This directory contains the tests of the serverless gateway that are not Go unit tests:
scenarios to run by hand, which show the interfaces and sinks with a real function, and
the suites and tools the gateway is checked and measured with.

| Directory | What it is |
|---|---|
| `mjpeg*`, `rtsp_*`, `websocket_*`, `extproc`, `openinference` | scenarios: a function, its `dh-gateway.yaml` and a `run.sh` |
| [behaviour](behaviour/README.md) | the Python handler API as functions see it, against recorded results |
| [conformance](conformance/README.md) | the gateway in front of a server: the same client directly and through it, compared |
| [worker](worker/README.md) | the conformance suite of the worker protocol, run against the Python worker and a sample worker in Go; for a worker of another language too |
| [extproc/passthrough](extproc/passthrough/run.sh) | a real Envoy with an external processor reached directly and through the gateway |
| [websocket_passthrough](websocket_passthrough/run.sh) | a WebSocket server of the `websockets` package behind the gateway, and a client of both |
| [openai](openai/README.md) | the `openai` interface with the official Python client, against a scripted server; and a real engine, llama.cpp, behind the gateway |
| [sidecar](sidecar/README.md) | the gateway and its workload in two containers of one pod |
| [openinference/integration](openinference/README.md) | a pytest suite over REST, gRPC and Triton's clients |
| [bench](bench/README.md) | benchmarks |
| [cgo](cgo/README.md) | the image that builds and tests the gateway with TVM and H.264 |
| `harness` | starts a function under the gateway, or the gateway in front of a server, for the suites above |

## Available Tests

### MJPEG Interface Tests

#### 1. **mjpeg** - MJPEG to MJPEG
Basic MJPEG interface with MJPEG sink for re-streaming processed frames.

- **Interface**: MJPEG stream consumer
- **Sink**: MJPEG HTTP server
- **Processing Factor**: 1 (every frame)
- **Use Case**: Re-streaming camera feeds with processing applied

See [mjpeg/dh-gateway.yaml](mjpeg/dh-gateway.yaml) and its handler.

#### 2. **mjpeg-rtsp** - MJPEG to RTSP
Process MJPEG frames and stream to RTSP protocol.

- **Interface**: MJPEG stream consumer
- **Sink**: RTSP server
- **Processing Factor**: 1 (every frame)
- **Use Case**: Converting MJPEG streams to RTSP for better compatibility

See [mjpeg-rtsp/README.md](mjpeg-rtsp/README.md) for details.

#### 3. **mjpeg-websocket** - MJPEG to WebSocket
Forward MJPEG frames to WebSocket endpoints.

- **Interface**: MJPEG stream consumer
- **Sink**: WebSocket client
- **Processing Factor**: 2 (every 2nd frame)
- **Use Case**: Real-time frame delivery to WebSocket-based dashboards
- **Includes**: WebSocket test server (`websocket_test_server.py`)

See [mjpeg-websocket/README.md](mjpeg-websocket/README.md) for details.

#### 4. **mjpeg-webhook** - MJPEG to Webhook
Send frame analysis results to HTTP webhooks.

- **Interface**: MJPEG stream consumer
- **Sink**: Webhook (HTTP POST)
- **Processing Factor**: 5 (every 5th frame)
- **Use Case**: Sending frame metadata and analysis to REST APIs
- **Includes**: Webhook test server (`webhook_test_server.py`)

See [mjpeg-webhook/README.md](mjpeg-webhook/README.md) for details.

### WebSocket Interface Tests

#### 5. **websocket_discrete** - Discrete WebSocket Processing
Process individual WebSocket messages as discrete events.

- **Interface**: WebSocket server (discrete mode)
- **Processing**: The latest message of each client at every interval
- **Use Case**: Processing independent WebSocket events

See [websocket_discrete/README.md](websocket_discrete/README.md) for details.

#### 6. **websocket_stream** - Streaming WebSocket Processing
Aggregate WebSocket messages into continuous streams.

- **Interface**: WebSocket server (stream mode)
- **Processing**: Aggregated byte streams
- **Use Case**: Processing continuous data streams over WebSocket

See [websocket_stream/README.md](websocket_stream/README.md) for details.

### Other Tests

#### 7. **extproc** - External Processor
An Envoy external processor: the function sees requests and responses on their way
through the proxy. `extproc/envoy-compose` has Envoy and an upstream service.

#### 8. **openinference** - Open Inference Protocol v2
Three example model services and a pytest suite.

See [openinference/README.md](openinference/README.md) for details.

## Test Structure

Each test directory follows a consistent structure:

```
test/<test-name>/
├── README.md                 # Test documentation
├── run.sh                    # Script to run the test
├── dh-gateway.yaml           # Configuration of the gateway
├── test_handler.py           # Python handler implementation
└── *_test_server.py          # Optional test servers (WebSocket, Webhook)
```

## Running Tests

### General Pattern

1. Navigate to the project root directory
2. For tests with external servers (WebSocket, Webhook):
   - First start the test server in a separate terminal
3. Run the test script:
   ```bash
   sh ./test/<test-name>/run.sh
   ```

### Prerequisites

- Go, the version of `go.mod`
- Python 3 for the function: `python3` of `PATH`, or the interpreter `DH_PYTHON` names.
  The gateway's Python worker needs nothing installed; a function needs what its
  `test_handler.py` imports
- Additional dependencies per test:
  - **mjpeg-websocket**: the `websockets` Python package, for its test server
  - **rtsp tests**: Docker, for the go2rtc server of their `docker-compose.yaml`, and
    Whisper or YOLO for their handlers
  - **rtsp_video-webhook**: libopenh264; its `run.sh` builds the gateway with
    `-tags openh264` ([docs/openh264.md](../docs/openh264.md))

## Configuration

Each test includes a `dh-gateway.yaml` that defines:

- the **workload**: the Python handler (`module:function`) and its `workers`
- the **interface** (`mjpeg`, `rtsp`, `websocket`, ...) with its attributes next to `kind`
- its **sink**, where it has one, with its attributes next to `kind`

The health endpoint of a running gateway is on `:8082` (`/ready`).

## Sink Integration Tests

The following tests demonstrate the sink abstraction integration:

| Test | Source | Destination | Data Flow |
|------|--------|-------------|-----------|
| mjpeg | MJPEG stream | MJPEG HTTP | JPEG frames → Processing → JPEG frames |
| mjpeg-rtsp | MJPEG stream | RTSP server | JPEG frames → Processing → RTSP video |
| mjpeg-websocket | MJPEG stream | WebSocket | JPEG frames → Processing → Binary messages |
| mjpeg-webhook | MJPEG stream | HTTP webhook | JPEG frames → Processing → JSON metadata |

## Development

### Adding a New Test

1. Create a new directory under `test/`
2. Add required files:
   - `README.md` - Documentation
   - `run.sh` - Execution script
   - `dh-gateway.yaml` - Configuration of the gateway
   - `test_handler.py` - Handler implementation
   - in `run.sh`, put the directory of the handler and `py/` of this repository on
     `PYTHONPATH`, as the existing scripts do
3. Make `run.sh` executable: `chmod +x test/<name>/run.sh`
4. Document the test in this README

### Modifying Handlers

Handlers are Python functions that:
- Receive events from interfaces
- Process the data (transform, analyze, etc.)
- Return responses that may be forwarded to sinks

Example handler structure:
```python
def handler_serve(context, event):
    # Access event data
    data = event.body
    
    # Process data
    result = process(data)
    
    # Return response
    return context.Response(
        body=result,
        status_code=200,
        content_type="application/json"
    )
```

## Troubleshooting

### Common Issues

1. **Python import errors**
   - Ensure PYTHONPATH is set correctly in run.sh
   - Install what the handler imports in the interpreter that runs it

2. **Port conflicts**
   - Check if ports are already in use (8080, 8081, 8554, 9090, etc.)
   - Modify port numbers in YAML configurations

3. **Connection errors**
   - Verify test servers are running before starting the gateway
   - Check network connectivity to external services
   - Review firewall settings

4. **Build errors**
   - Run `go build ./cmd/dhgateway` to check for compilation issues
   - Ensure all dependencies are available

### Logs

Tests output logs to stdout/stderr. Look for:
- Connection status
- Frame processing logs
- Error messages and stack traces
- Performance metrics

## Related Documentation

- [README](../README.md) - Interfaces, sinks and their attributes
- [Design](../docs/design/serverless-gateway.md) - How the gateway works, section 6.7.4 for media
- [pkg/iface](../pkg/iface/) and [pkg/sink](../pkg/sink/) - Implementation

## Contributing

When adding new tests:
1. Follow the existing directory structure
2. Include comprehensive README documentation
3. Add test servers where appropriate
4. Update this main README with the new test
5. Ensure tests run successfully before submitting
