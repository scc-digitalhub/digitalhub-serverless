The integration tests run the processor with the Python functions in `functions/`.

They require a Python environment with the packages of the runtime image: `nuclio-sdk==0.5.15`
and `msgpack` (the versions of nuclio's 1.14.2 handler image, whose wrapper
`_nuclio_wrapper.py` and `wrapper_common.py` are copied here).

 - by default the interpreter is `../venv3.10/bin/python3.10`;
 - `INTEGRATION_PYTHON` selects another one (e.g. `INTEGRATION_PYTHON=$PWD/../.venv/bin/python`).

Run them from this directory:

    go test ./...

The processor is built once, without cgo (the TVM runtime needs TVM's native libraries);
`INTEGRATION_PROCESSOR_BIN` selects an existing binary instead. Each test gives its HTTP
trigger a free port and disables the processor's web admin and health check servers, so no
fixed port needs to be available.
