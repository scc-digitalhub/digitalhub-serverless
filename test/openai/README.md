# The openai interface with the official client

The `openai` interface relays to a server of the OpenAI APIs and must not be noticed by
their clients. This suite runs the official Python client against a scripted server
twice, directly and through the gateway, and compares what the client got.

```bash
python -m pip install -r test/openai/requirements.txt
python -m pytest test/openai          # or: make test-openai
```

The fixtures build the gateway and the server, and start both on free ports.
`OPENAI_GATEWAY_BIN` and `OPENAI_MOCK_BIN` name binaries that are built already.

| Test | |
|---|---|
| `test_chat`, `test_chat_stream`, `test_completions`, `test_responses`, `test_embeddings` | the answers and every chunk of the streams are equal, with and without the usage of a stream |
| `test_stream_arrives_as_it_is_generated` | the first token is there at once, and the others one by one |
| `test_audio_upload`, `test_speech_download` | a 1 MB upload in a form, and audio streamed back |
| `test_models`, `test_unknown_path` | what the gateway has no table entry for is relayed as plain HTTP |
| `test_realtime` | the realtime API over a WebSocket |
| `test_errors_of_the_server_are_its_own` | 400, 404, 429 and 500 of the server raise the same exception with the same body; a stream cut by the server is an error for the client |
| `test_a_client_that_leaves_stops_the_server` | closing a stream cancels the generation |
| `test_credentials_reach_the_server_and_not_the_log` | the API key and the prompt are in no log line |
| `test_telemetry` | the Prometheus endpoint of the gateway has the duration, the tokens by type, the time to the first token and per token, by operation and by the model the server named |
| `test_errors_of_the_gateway_look_like_errors_of_the_api` | with the server gone: `InternalServerError`, status 502, code `gateway_upstream`; the gateway not ready and still live |

The scripted server is [pkg/iface/openai/openaitest](../../pkg/iface/openai/openaitest):
what it answers depends only on the request, and headers of the request steer it
(`X-Mock-Tokens`, `X-Mock-Interval`, `X-Mock-Fail`, `X-Mock-Abort-After`, `X-Mock-Gzip`).
`go run ./test/openai/mock -address 127.0.0.1:8001 -models my-model` runs it by hand.

## A real engine

[llamacpp/run.sh](llamacpp/run.sh) puts a real engine behind the gateway: llama.cpp's
server with a 135 M parameter model, in its own image, with the gateway mounted into the
image and made its command, as the layer volume does in a pod.

```bash
PYTHON=venv/bin/python sh test/openai/llamacpp/run.sh
```

It downloads the image (0.9 GB) and the model (about 100 MB, kept in `MODEL_CACHE`), runs
the same engine a second time without the gateway, and points the official client at
both with sampling turned off: a chat and a stream give the same text and the same
usage, the engine's own `/tokenize` and its errors are relayed, the gates pass after the
model is loaded and a warm-up chat is answered, and the metrics are under the model name
the engine reports. Then SIGTERM, and the gateway stops the engine and exits with 0.

It is not run in CI. vLLM, the first engine DigitalHub Core will put behind the
interface, needs a GPU host and has not been run here.
