# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0
"""
The official client against a real engine, directly and through the gateway:
the same requests, with sampling turned off so that the answers can be
compared. Then the telemetry the gateway produced. Run by run.sh.

    python check.py <direct base URL> <gateway base URL> <gateway health URL>
"""

import re
import sys

import requests
from openai import OpenAI

direct_url, gateway_url, health_url = sys.argv[1:4]
MODEL = "smol"
MESSAGES = [{"role": "user", "content": "Name three colours."}]
GREEDY = dict(temperature=0, seed=1, max_tokens=24)
failures = []


def check(condition, what):
    print(("ok      " if condition else "FAILED  ") + what)
    if not condition:
        failures.append(what)


def both(call):
    return call(OpenAI(base_url=direct_url + "/v1", api_key="none", max_retries=0)), \
        call(OpenAI(base_url=gateway_url + "/v1", api_key="none", max_retries=0))


def comparable(answer):
    """What an answer says, without what the engine measures of each run: its
    timings, and how much of the prompt it found in its cache."""
    answer = answer.model_dump()
    choice = answer["choices"][0]
    return {
        "model": answer["model"], "object": answer["object"],
        "content": choice["message"]["content"], "role": choice["message"]["role"], "finish_reason": choice["finish_reason"],
        "prompt_tokens": answer["usage"]["prompt_tokens"], "completion_tokens": answer["usage"]["completion_tokens"],
    }


direct, relayed = both(lambda client: comparable(client.chat.completions.create(model=MODEL, messages=MESSAGES, **GREEDY)))
check(relayed == direct, "a chat is answered the same directly and through the gateway")
if relayed != direct:
    print("        directly:           ", direct)
    print("        through the gateway:", relayed)
check(relayed["completion_tokens"] > 0 and relayed["content"], "the answer has content and a usage")
print("        answer:", repr(relayed["content"][:80]))


def stream(client):
    text, usage, chunks = "", None, 0
    for chunk in client.chat.completions.create(model=MODEL, messages=MESSAGES, stream=True,
                                                stream_options={"include_usage": True}, **GREEDY):
        chunks += 1
        if chunk.choices and chunk.choices[0].delta.content:
            text += chunk.choices[0].delta.content
        if chunk.usage:
            usage = (chunk.usage.prompt_tokens, chunk.usage.completion_tokens)
    return text, usage, chunks


direct, relayed = both(stream)
check(relayed == direct, f"a stream carries the same text, usage and number of chunks ({relayed[2]})")
check(relayed[1] is not None, "the stream carries its usage when the client asks for it")

direct, relayed = both(lambda client: sorted(model.id for model in client.models.list()))
check(relayed == direct and MODEL in relayed, f"the models are listed the same: {relayed}")

# The engine answers under its own name, whatever name a client asks for:
# the metrics of the gateway are labelled with it, and a client cannot make
# as many series as it likes by asking for as many models.
made_up = OpenAI(base_url=gateway_url + "/v1", api_key="none", max_retries=0).chat.completions.create(
    model="a-name-the-client-made-up", messages=MESSAGES, max_tokens=2)
check(made_up.model == MODEL, f"asked for a model it does not have, the engine names its own: {made_up.model}")

# the engine's own API, which the gateway knows nothing about
direct = requests.post(direct_url + "/tokenize", json={"content": "three small words"}, timeout=30)
relayed = requests.post(gateway_url + "/tokenize", json={"content": "three small words"}, timeout=30)
check(relayed.status_code == direct.status_code == 200 and relayed.json() == direct.json(), "the engine's /tokenize is relayed")

# an error of the engine
direct = requests.post(direct_url + "/v1/chat/completions", json={"model": MODEL, "messages": "not a list"}, timeout=30)
relayed = requests.post(gateway_url + "/v1/chat/completions", json={"model": MODEL, "messages": "not a list"}, timeout=30)
check(relayed.status_code == direct.status_code >= 400 and relayed.json() == direct.json()
      and "x-dh-gateway-error" not in relayed.headers, f"an error of the engine is relayed as it is ({relayed.status_code})")

# the readiness the gateway reports, and what it learned from the calls
ready = requests.get(health_url + "/ready", timeout=5).json()
gates = {gate["name"]: gate["state"] for gate in ready["gates"]}
check(ready["ready"] and gates["workload.initialized"] == "passed" and gates["workload.warm"] == "passed", f"the gates passed: {gates}")

metrics = requests.get(health_url + "/metrics", timeout=5).text


def total(name, **labels):
    found = 0.0
    for line in metrics.splitlines():
        match = re.match(r"^(\w+)\{(.*)\} ([0-9.e+-]+)$", line)
        if match and match.group(1) == name:
            have = dict(re.findall(r'(\w+)="([^"]*)"', match.group(2)))
            if all(have.get(label) == value for label, value in labels.items()):
                found += float(match.group(3))
    return found


models = set(re.findall(r'gen_ai_response_model="([^"]*)"', metrics))
print("        model the engine names in its answers:", models)
check(len(models) == 1, "the calls are counted under the one model the engine names")
check(total("gen_ai_server_request_duration_seconds_count", gen_ai_operation_name="chat") >= 2, "the duration of the chats is recorded")
check(total("gen_ai_client_token_usage_sum", gen_ai_token_type="output") > 0, "the output tokens are counted")
check(total("gen_ai_client_token_usage_sum", gen_ai_token_type="input") > 0, "the input tokens are counted")
check(total("gen_ai_server_time_to_first_token_seconds_count") >= 1, "the time to the first token of the stream is recorded")
check(total("gen_ai_server_time_per_output_token_seconds_count") >= 1, "the time per output token of the stream is recorded")

sys.exit(1 if failures else 0)
