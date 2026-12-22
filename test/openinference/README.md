# OpenInference Trigger Test

This directory contains example services and integration tests for the OpenInference trigger.

## Example Services

Three Python services in [examples/](examples/), each with its handler and `processor.yaml`:

| Service | Model | REST (run.sh) | gRPC (run.sh) | Shows |
|---|---|---|---|---|
| [tensor_echo](examples/tensor_echo/echo.py) | `echo` | 18080 | 19080 | Every datatype round trip; error and non-finite paths, selected by the `op` parameter |
| [linear_classifier](examples/linear_classifier/classifier.py) | `classifier` | 18081 | 19081 | A numpy model: nested `tolist()` outputs, FP16 (raw over gRPC), INT64, BYTES, requested outputs, a `temperature` parameter |
| [text_service](examples/text_service/text.py) | `text` | 18082 | 19082 | BYTES: UTF-8 text as strings, binary data as base64 with `"content_type": "base64"` |

[examples/platform.yaml](examples/platform.yaml) disables the web admin (:8081) and health check
(:8082) servers each processor starts by default, so the services can run side by side.

Run one in the foreground (the processor is built without cgo, which leaves out the TVM runtime):

```bash
PYTHON=/path/to/venv/bin/python test/openinference/examples/run.sh linear_classifier

curl -s localhost:18081/v2/models/classifier/infer -d '{"inputs":[{"name":"features",
  "datatype":"FP32","shape":[1,4],"data":[5.1,3.5,1.4,0.2]}]}'
```

`PYTHON` runs the handler; it needs `nuclio-sdk==0.5.15` (the version of the 1.14.2 handler image the runtime images are built from), `msgpack` and `numpy`.

## Integration Tests

[integration/](integration/) is a pytest suite that builds the processor, starts the three example
services and tests them over REST, over gRPC (typed and raw contents) and with Triton's clients
(`tritonclient` HTTP and gRPC):

```bash
python -m venv .venv-oi && .venv-oi/bin/pip install -r test/openinference/integration/requirements.txt
.venv-oi/bin/python -m pytest test/openinference/integration
```

| File | Covers |
|---|---|
| `test_protocol.py` | Health, server and model metadata, model readiness, routing, request validation on both protocols |
| `test_echo.py` | Exact round trip of every datatype (boundary values) over REST, gRPC contents and gRPC raw; scalar, empty and high-rank shapes; binary BYTES; parameters; NaN/Infinity; function errors and exceptions; 4.9MB tensors; concurrent requests |
| `test_classifier.py` | Model outputs against the model's own `predict`; FP16 raw replies; requested outputs; `tritonclient` interoperability |
| `test_text.py` | BYTES text, binary and mixed, through every path, `tritonclient` included |

Environment variables:

- `OI_PROCESSOR_BIN` - use this processor binary instead of building one
- `OI_PYTHON` - interpreter running the handlers (default: the one running pytest)
- `OI_EXTERNAL=1` - test services that are already running (e.g. via `examples/run.sh`), on the
  ports of the examples' `processor.yaml`

Otherwise each service gets free REST and gRPC ports, written into a copy of its `processor.yaml`,
so no fixed port needs to be available.

The services' logs are attached to failing tests. The `tritonclient.grpc` checks run in a
subprocess ([integration/triton_grpc_client.py](integration/triton_grpc_client.py)): its protobuf
modules and this directory's `grpc_service_pb2` both define `grpc_service.proto`, which protobuf
allows only once per process.

The rest of this document describes the earlier manual test scripts.

## Test Structure

- `test_handler.py` - Python handler that processes inference requests
- `openinference-processor.yaml` - Configuration for the test function
- `run.sh` - Script to start the processor with the test configuration
- `test_rest_client.py` - Comprehensive REST API test client
- `test_grpc_client.py` - gRPC API test client (placeholder - requires proto code generation)
- `../nuclio-wrapper/` - the nuclio Python wrapper shared by the tests

## Running the Tests

### 1. Start the Test Server

From the project root directory:

```bash
cd test/openinference
chmod +x run.sh
./run.sh
```

The server will start with:
- REST API on `http://localhost:8080/v2/`
- gRPC API on `localhost:9000`

### 2. Run REST API Tests

In a separate terminal:

```bash
cd test/openinference
python3 test_rest_client.py --wait
```

## Test Coverage

### REST API Tests

1. **Health Endpoints**
   - `/v2/health/live` - Server liveness check
   - `/v2/health/ready` - Server readiness check

2. **Metadata Endpoints**
   - `/v2/models/{model_name}` - Model metadata

3. **Inference Endpoint** - `/v2/models/{model_name}/infer`
   - FP32 tensor inference
   - INT64 tensor inference
   - BYTES (string) tensor inference
   - Boolean tensor inference
   - Multiple inputs in single request
   - Inference with parameters (temperature, max_tokens, etc.)

### gRPC API Tests

The gRPC test client is a placeholder that requires Python gRPC code generation from the proto files.

To generate the gRPC code:

```bash
# Install required tools
pip install grpcio grpcio-tools

# Generate Python gRPC code
python -m grpc_tools.protoc \
    -I../../pkg/proto/inference/v2 \
    --python_out=. \
    --grpc_python_out=. \
    ../../pkg/proto/inference/v2/grpc_service.proto
```

## Manual Testing

### Using curl

```bash
# Check server is live
curl http://localhost:8080/v2/health/live

# Get model metadata
curl http://localhost:8080/v2/models/test-model

# Send inference request
curl -X POST http://localhost:8080/v2/models/test-model/infer \
  -H "Content-Type: application/json" \
  -d '{
    "id": "test-001",
    "inputs": [
      {
        "name": "input",
        "datatype": "FP32",
        "shape": [1, 3],
        "data": [1.0, 2.0, 3.0]
      }
    ]
  }'
```

### Using grpcurl

```bash
# Install grpcurl
brew install grpcurl

# List services
grpcurl -plaintext localhost:9000 list

# Call ServerLive
grpcurl -plaintext localhost:9000 inference.GRPCInferenceService/ServerLive

# Call ModelMetadata
grpcurl -plaintext -d '{"name": "test-model", "version": "1.0"}' \
  localhost:9000 inference.GRPCInferenceService/ModelMetadata

# Send inference request
grpcurl -plaintext -d '{
  "model_name": "test-model",
  "model_version": "1.0",
  "id": "test-001",
  "inputs": [
    {
      "name": "input",
      "datatype": "FP32",
      "shape": [1, 3],
      "contents": {
        "fp32_contents": [1.0, 2.0, 3.0]
      }
    }
  ]
}' localhost:9000 inference.GRPCInferenceService/ModelInfer
```

## Expected Behavior

The test handler multiplies all numeric input values by 2:
- FP32/FP64: `[1.0, 2.0, 3.0]` → `[2.0, 4.0, 6.0]`
- INT types: `[10, 20, 30]` → `[20, 40, 60]`
- BOOL: `[true, false]` → `[false, true]`
- BYTES: `["hello", "world"]` → `["HELLO", "WORLD"]`

## Configuration

The test uses the following configuration in `openinference-processor.yaml`:

```yaml
triggers:
  openinference:
    kind: openinference
    attributes:
      model_name: "test-model"
      model_version: "1.0"
      enable_rest: true
      enable_grpc: true
      rest_port: 8080
      grpc_port: 9000
      input_tensors:
        - name: "input"
          datatype: "FP32"
          shape: [1, 224, 224, 3]
        - name: "text_input"
          datatype: "BYTES"
          shape: [1]
      output_tensors:
        - name: "output_input"
          datatype: "FP32"
          shape: [1, 224, 224, 3]
        - name: "output_text_input"
          datatype: "BYTES"
          shape: [1]
```

Attribute keys are snake_case (`model_name`, `input_tensors`, `datatype`); keys spelled
differently are ignored without an error.

## Troubleshooting

1. **Port already in use**: Change the `restPort` or `grpcPort` in the YAML config
2. **Handler errors**: Check the logs in the terminal running `run.sh`
3. **Import errors**: Ensure `PYTHONPATH` and `NUCLIO_PYTHON_WRAPPER_PATH` are set correctly (run.sh handles this)
4. **gRPC tests**: Remember to generate the Python gRPC code first

## References

- [OpenInference Protocol](https://github.com/triton-inference-server/server/blob/main/docs/protocol/extension_openinference.md)
- [KServe V2 Inference Protocol](https://kserve.github.io/website/modelserving/data_plane/v2_protocol/)
