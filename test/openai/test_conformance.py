# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0
"""
The openai interface, seen with the official Python client: every call is
made against the server directly and through the gateway, and the client must
see the same. Then: what the gateway says when it fails a call itself, that a
client that leaves stops the server, and the telemetry the gateway produced.
"""

import io
import json
import re
import time

import openai
import pytest
import requests
from websockets.sync.client import connect

from conftest import MODEL

MESSAGES = [{"role": "user", "content": "say three words"}]


def both(stack, call):
    """Runs call(client) against the server and through the gateway."""
    direct = call(stack.direct.client())
    relayed = call(stack.gateway.client())
    return direct, relayed


def test_chat(stack):
    direct, relayed = both(stack, lambda client: client.chat.completions.create(
        model=MODEL, messages=MESSAGES, max_tokens=6, temperature=0.2).model_dump())
    assert relayed == direct
    assert relayed["choices"][0]["message"]["content"] == "t0 t1 t2 t3 t4 t5"
    assert relayed["choices"][0]["finish_reason"] == "stop"
    assert relayed["usage"] == {**relayed["usage"], "prompt_tokens": 3, "completion_tokens": 6, "total_tokens": 9}


@pytest.mark.parametrize("include_usage", [True, False])
def test_chat_stream(stack, include_usage):
    def stream(client):
        options = {"stream_options": {"include_usage": True}} if include_usage else {}
        chunks = client.chat.completions.create(model=MODEL, messages=MESSAGES, max_tokens=5, stream=True, **options)
        return [chunk.model_dump() for chunk in chunks]

    direct, relayed = both(stack, stream)
    assert relayed == direct
    text = "".join(chunk["choices"][0]["delta"].get("content") or "" for chunk in relayed if chunk["choices"])
    assert text == "t0 t1 t2 t3 t4"
    usage = [chunk["usage"] for chunk in relayed if chunk.get("usage")]
    assert bool(usage) == include_usage
    if include_usage:
        assert usage[-1]["completion_tokens"] == 5


def test_stream_arrives_as_it_is_generated(stack):
    # 5 tokens, one every 200 ms: the first must be there long before the last
    client = stack.gateway.client()
    began = time.monotonic()
    arrivals = []
    for chunk in client.chat.completions.create(model=MODEL, messages=MESSAGES, max_tokens=5, stream=True,
                                                extra_headers={"X-Mock-Interval": "200ms"}):
        if chunk.choices and chunk.choices[0].delta.content:
            arrivals.append(time.monotonic() - began)
    assert len(arrivals) == 5
    assert arrivals[0] < 0.15, f"the first token came after {arrivals[0]:.3f}s"
    gaps = [later - earlier for earlier, later in zip(arrivals, arrivals[1:])]
    assert all(0.1 < gap < 0.4 for gap in gaps), f"tokens arrived {gaps} apart, sent 0.2s apart"


def test_completions(stack):
    direct, relayed = both(stack, lambda client: client.completions.create(
        model=MODEL, prompt="once upon a time", max_tokens=4).model_dump())
    assert relayed == direct
    assert relayed["choices"][0]["text"] == "t0 t1 t2 t3"

    def stream(client):
        return [chunk.model_dump() for chunk in client.completions.create(model=MODEL, prompt="once", max_tokens=3, stream=True)]
    direct, relayed = both(stack, stream)
    assert relayed == direct and len(relayed) >= 3


def test_responses(stack):
    direct, relayed = both(stack, lambda client: client.responses.create(model=MODEL, input="say three words").model_dump())
    assert relayed == direct
    assert relayed["usage"]["input_tokens"] == 3 and relayed["usage"]["output_tokens"] == 8

    def stream(client):
        return [event.model_dump() for event in client.responses.create(model=MODEL, input="say three words", stream=True)]
    direct, relayed = both(stack, stream)
    assert relayed == direct
    kinds = [event["type"] for event in relayed]
    assert kinds[0] == "response.created" and kinds[-1] == "response.completed" and "response.output_text.delta" in kinds


def test_embeddings(stack):
    direct, relayed = both(stack, lambda client: client.embeddings.create(
        model=MODEL, input=["first text", "second"], encoding_format="float").model_dump())
    assert relayed == direct
    assert len(relayed["data"]) == 2 and relayed["usage"]["prompt_tokens"] == 3


def test_audio_upload(stack):
    audio = b"RIFF" + bytes(range(256)) * 4096  # 1 MB
    direct, relayed = both(stack, lambda client: client.audio.transcriptions.create(
        model=MODEL, file=("speech.wav", io.BytesIO(audio), "audio/wav")).model_dump())
    assert relayed == direct
    assert relayed["text"] == f"{len(audio)} bytes of audio"


def test_speech_download(stack):
    def speak(client):
        with client.audio.speech.with_streaming_response.create(model=MODEL, voice="alloy", input="say this") as response:
            return response.headers.get("content-type"), response.read()
    direct, relayed = both(stack, speak)
    assert relayed == direct
    assert relayed[0] == "audio/wav" and len(relayed[1]) == 16016


def test_models(stack):
    direct, relayed = both(stack, lambda client: [model.model_dump() for model in client.models.list()])
    assert relayed == direct
    assert [model["id"] for model in relayed] == [MODEL]


def test_unknown_path(stack):
    # an endpoint neither the client nor the gateway knows: it is plain HTTP
    def call(client):
        return client.post("/engine/new_endpoint?beta=1", body={"anything": [1, 2, 3]}, cast_to=object)
    direct, relayed = both(stack, call)
    assert relayed == direct
    assert relayed["path"] == "/v1/engine/new_endpoint" and relayed["query"] == "beta=1" and relayed["body_bytes"] > 0


def test_realtime(stack):
    def session(target):
        with connect("ws" + target.url.removeprefix("http") + f"/realtime?model={MODEL}",
                     additional_headers={"Authorization": "Bearer sk-conformance-key"}) as socket:
            created = json.loads(socket.recv())
            socket.send(json.dumps({"type": "response.create", "response": {"instructions": "hi"}}))
            done = json.loads(socket.recv())
            return created, done
    direct, relayed = session(stack.direct), session(stack.gateway)
    assert relayed == direct
    assert relayed[0]["type"] == "session.created" and relayed[0]["session"]["model"] == MODEL
    assert relayed[1]["echo"]["type"] == "response.create"


def error_of(call):
    with pytest.raises(openai.APIStatusError) as raised:
        call()
    error = raised.value
    return type(error).__name__, error.status_code, error.body, error.response.headers.get("x-dh-gateway-error")


def test_errors_of_the_server_are_its_own(stack):
    # a model the server does not have
    direct, relayed = both(stack, lambda client: error_of(
        lambda: client.chat.completions.create(model="no-such-model", messages=MESSAGES)))
    assert relayed == direct
    assert relayed[0] == "NotFoundError" and relayed[2]["code"] == "model_not_found" and relayed[3] is None

    # a failure of the server
    for status, kind in ((500, "InternalServerError"), (429, "RateLimitError"), (400, "BadRequestError")):
        direct, relayed = both(stack, lambda client: error_of(
            lambda: client.chat.completions.create(model=MODEL, messages=MESSAGES, extra_headers={"X-Mock-Fail": str(status)})))
        assert relayed == direct
        assert relayed[0] == kind and relayed[1] == status and relayed[2]["code"] == "mock_error" and relayed[3] is None

    # a server that dies in the middle of a stream: the client is not given a short answer as a whole one
    def cut(client):
        with pytest.raises(Exception) as raised:
            for _ in client.chat.completions.create(model=MODEL, messages=MESSAGES, max_tokens=10, stream=True,
                                                    extra_headers={"X-Mock-Abort-After": "3"}):
                pass
        return type(raised.value).__name__
    direct, relayed = both(stack, cut)
    assert relayed == direct


def test_a_client_that_leaves_stops_the_server(stack):
    before = stack.stats()["cancelled"]
    client = stack.gateway.client()
    stream = client.chat.completions.create(model=MODEL, messages=MESSAGES, max_tokens=1000, stream=True,
                                            extra_headers={"X-Mock-Interval": "20ms"})
    for index, _ in enumerate(stream):
        if index == 3:
            break
    stream.close()
    client.close()
    deadline = time.monotonic() + 3
    while stack.stats()["cancelled"] == before and time.monotonic() < deadline:
        time.sleep(0.02)
    assert stack.stats()["cancelled"] == before + 1, "the server goes on generating for a client that left"


def test_credentials_reach_the_server_and_not_the_log(stack):
    stack.gateway.client().chat.completions.create(model=MODEL, messages=[{"role": "user", "content": "a very secret prompt"}])
    assert stack.stats()["last_headers"]["Authorization"] == ["Bearer sk-conformance-key"]
    log = stack.gateway_log.read_text()
    assert "sk-conformance-key" not in log and "a very secret prompt" not in log


def series(metrics, name, **labels):
    """The values of the series of a metric whose labels include the given ones."""
    values = []
    for line in metrics.splitlines():
        match = re.match(r"^(\w+)\{(.*)\} ([0-9.e+-]+)$", line)
        if not match or match.group(1) != name:
            continue
        found = dict(re.findall(r'(\w+)="([^"]*)"', match.group(2)))
        if all(found.get(label) == value for label, value in labels.items()):
            values.append(float(match.group(3)))
    return values


def test_telemetry(stack):
    """What the gateway learned from the calls above, without the server or
    the client doing anything for it."""
    client = stack.gateway.client()
    client.chat.completions.create(model=MODEL, messages=MESSAGES, max_tokens=7)
    list(client.chat.completions.create(model=MODEL, messages=MESSAGES, max_tokens=7, stream=True,
                                        stream_options={"include_usage": True}, extra_headers={"X-Mock-Interval": "5ms"}))
    client.embeddings.create(model=MODEL, input="one two", encoding_format="float")
    with pytest.raises(openai.NotFoundError):
        client.chat.completions.create(model="a-model-nobody-has", messages=MESSAGES)
    metrics = stack.metrics()
    chat = {"gen_ai_operation_name": "chat", "gen_ai_response_model": MODEL}

    # how long the calls took, by operation and by the model that answered
    assert sum(series(metrics, "gen_ai_server_request_duration_seconds_count", **chat)) >= 2
    assert sum(series(metrics, "gen_ai_server_request_duration_seconds_count", gen_ai_operation_name="embeddings")) >= 1
    # the tokens, as the server counted them
    assert sum(series(metrics, "gen_ai_client_token_usage_sum", gen_ai_token_type="input", **chat)) >= 6
    assert sum(series(metrics, "gen_ai_client_token_usage_sum", gen_ai_token_type="output", **chat)) >= 14
    # streams: the time to the first token, and per token
    assert sum(series(metrics, "gen_ai_server_time_to_first_token_seconds_count", **chat)) >= 1
    assert sum(series(metrics, "gen_ai_server_time_per_output_token_seconds_count", **chat)) >= 1
    # an error of the server is counted with its status
    assert sum(series(metrics, "gen_ai_server_request_duration_seconds_count", gen_ai_operation_name="chat", error_type="404")) >= 1
    # a model that a client asked for and no server has is not a label
    assert "a-model-nobody-has" not in metrics
    # the metrics of every HTTP interface are there too
    assert sum(series(metrics, "http_server_request_duration_seconds_count", http_request_method="POST")) >= 2


def test_errors_of_the_gateway_look_like_errors_of_the_api(lone_stack):
    stack, stop_server = lone_stack
    client = stack.gateway.client()
    assert client.chat.completions.create(model=MODEL, messages=MESSAGES).choices[0].finish_reason == "stop"

    stop_server()
    kind, status, body, reason = error_of(lambda: client.chat.completions.create(model=MODEL, messages=MESSAGES))
    assert (kind, status, reason) == ("InternalServerError", 502, "upstream")
    assert body["code"] == "gateway_upstream" and body["type"] == "server_error"
    assert "could not reach the model server" in body["message"]

    # the gateway says it is not ready, and stays up: it is the server that restarts
    deadline = time.monotonic() + 10
    while requests.get(stack.gateway.health + "/ready", timeout=2).status_code == 200 and time.monotonic() < deadline:
        time.sleep(0.05)
    ready = requests.get(stack.gateway.health + "/ready", timeout=2)
    assert ready.status_code == 503 and ready.json()["ready"] is False
    assert requests.get(stack.gateway.health + "/live", timeout=2).status_code == 200
