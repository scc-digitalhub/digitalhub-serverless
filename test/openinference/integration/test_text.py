#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
BYTES through the text service: UTF-8 text reaches the function as plain
strings, binary data as flagged base64, and binary outputs (SHA-256 digests)
reach gRPC clients as raw bytes and REST clients as flagged base64.
"""

import base64
import hashlib

import grpc
import numpy as np
import pytest

from helpers import grpc_output, grpc_request, rest_output, rest_tensor, triton_grpc_infer, require_triton_grpc

TEXT = ["hello", "wörld", "日本語", "a \"quoted\" line\n"]
BINARY = [b"\xff\xfe\x00", b"ok", bytes(range(256))]


def expected(elements):
    return {
        "upper": [e.decode("utf-8", errors="replace").upper().encode("utf-8") for e in elements],
        "length": [len(e) for e in elements],
        "sha256": [hashlib.sha256(e).digest() for e in elements],
    }


def check(received, elements):
    reference = expected(elements)
    assert [bytes(e) for e in received["upper"]] == reference["upper"]
    assert received["length"].dtype == np.int32 and received["length"].tolist() == reference["length"]
    assert [bytes(e) for e in received["sha256"]] == reference["sha256"]


def as_bytes(values):
    return [v.encode("utf-8") if isinstance(v, str) else v for v in values]


def bytes_array(values):
    return np.array(as_bytes(values), dtype=np.object_)


def test_rest_text(text):
    response = text.infer({"inputs": [rest_tensor("text", "BYTES", np.array(TEXT, dtype=np.object_))]})
    assert response.status_code == 200, response.text
    body = response.json()
    outputs = {o["name"]: o for o in body["outputs"]}
    assert outputs["upper"]["data"] == [t.upper() for t in TEXT], "text goes back as plain strings"
    assert outputs["sha256"]["parameters"] == {"content_type": "base64"}, "binary goes back as flagged base64"
    assert outputs["sha256"]["data"][0] == base64.b64encode(hashlib.sha256(b"hello").digest()).decode()
    check({name: rest_output(body, name) for name in outputs}, as_bytes(TEXT))


def test_rest_binary(text):
    response = text.infer({"inputs": [rest_tensor("text", "BYTES", bytes_array(BINARY), binary=True)]})
    assert response.status_code == 200, response.text
    check({name: rest_output(response.json(), name) for name in ("upper", "length", "sha256")}, BINARY)


@pytest.mark.parametrize("raw", [False, True])
@pytest.mark.parametrize("values", [TEXT, BINARY, TEXT + BINARY], ids=["text", "binary", "mixed"])
def test_grpc(text, raw, values):
    response = text.grpc_infer(grpc_request("text", [("text", "BYTES", bytes_array(values))], raw=raw))
    assert bool(response.raw_output_contents) is raw
    sha256 = next(o for o in response.outputs if o.name == "sha256")
    assert "content_type" not in sha256.parameters, "gRPC carries the decoded digests"
    check({name: grpc_output(response, name) for name in ("upper", "length", "sha256")}, as_bytes(values))


def test_empty_element_is_rejected_by_the_service(text):
    message = "element 1 of 'text' is empty"
    response = text.infer({"inputs": [rest_tensor("text", "BYTES", np.array(["a", ""], dtype=np.object_))]})
    assert response.status_code == 400 and response.json() == {"error": message}
    with pytest.raises(grpc.RpcError) as error:
        text.grpc_infer(grpc_request("text", [("text", "BYTES", bytes_array(["a", ""]))], raw=True))
    assert error.value.code() == grpc.StatusCode.INVALID_ARGUMENT and error.value.details() == message


class TestTritonClient:
    def test_grpc(self, text):
        require_triton_grpc()
        values = TEXT + BINARY
        result = triton_grpc_infer(text.grpc_target, "text", [("text", "BYTES", bytes_array(values))])
        check(result["outputs"], as_bytes(values))

    def test_http(self, text):
        tritonhttp = pytest.importorskip("tritonclient.http")
        client = tritonhttp.InferenceServerClient(f"127.0.0.1:{text.rest_port}")
        tensor = tritonhttp.InferInput("text", [len(TEXT)], "BYTES")
        tensor.set_data_from_numpy(np.array(TEXT, dtype=np.object_), binary_data=False)
        outputs = [tritonhttp.InferRequestedOutput(name, binary_data=False) for name in ("upper", "length")]
        result = client.infer("text", [tensor], outputs=outputs)
        assert result.as_numpy("upper").tolist() == [t.upper() for t in TEXT]
        assert result.as_numpy("length").tolist() == [len(t.encode()) for t in TEXT]
        client.close()
