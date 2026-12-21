#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""Health, metadata, routing and request validation, over REST and gRPC."""

import struct

import grpc
import pytest

import grpc_service_pb2 as pb
from helpers import grpc_request


def rest_error(response, status):
    assert response.status_code == status, response.text
    assert response.headers["Content-Type"] == "application/json"
    return response.json()["error"]


def grpc_error(call, code):
    with pytest.raises(grpc.RpcError) as error:
        call()
    assert error.value.code() == code, error.value.details()
    return error.value.details()


class TestHealth:
    def test_rest(self, classifier):
        assert classifier.http.get(f"{classifier.url}/health/live").json() == {"live": True}
        assert classifier.http.get(f"{classifier.url}/health/ready").json() == {"ready": True}
        metadata = classifier.http.get(classifier.url).json()
        assert metadata["name"] == "digitalhub-serverless"

    def test_grpc(self, classifier):
        assert classifier.stub.ServerLive(pb.ServerLiveRequest()).live
        assert classifier.stub.ServerReady(pb.ServerReadyRequest()).ready
        assert classifier.stub.ServerMetadata(pb.ServerMetadataRequest()).name == "digitalhub-serverless"


class TestModelReady:
    def test_rest(self, classifier):
        assert classifier.http.get(f"{classifier.url}/models/classifier/ready").json() == {"ready": True}
        assert classifier.http.get(f"{classifier.url}/models/other/ready").status_code == 404

    @pytest.mark.parametrize("name,version,ready", [
        ("classifier", "", True), ("classifier", "3", True), ("classifier", "9", False), ("other", "", False),
    ])
    def test_grpc(self, classifier, name, version, ready):
        assert classifier.stub.ModelReady(pb.ModelReadyRequest(name=name, version=version)).ready is ready


class TestModelMetadata:
    EXPECTED_INPUTS = [{"name": "features", "datatype": "FP32", "shape": [-1, 4]}]
    EXPECTED_OUTPUTS = [
        {"name": "logits", "datatype": "FP32", "shape": [-1, 3]},
        {"name": "probabilities", "datatype": "FP16", "shape": [-1, 3]},
        {"name": "label", "datatype": "INT64", "shape": [-1]},
        {"name": "label_name", "datatype": "BYTES", "shape": [-1]},
    ]

    @pytest.mark.parametrize("path", ["/models/classifier", "/models/classifier/versions/3"])
    def test_rest(self, classifier, path):
        metadata = classifier.http.get(classifier.url + path).json()
        assert metadata["name"] == "classifier"
        assert metadata["versions"] == ["3"]
        assert metadata["platform"] == "python"
        assert metadata["inputs"] == self.EXPECTED_INPUTS
        assert metadata["outputs"] == self.EXPECTED_OUTPUTS

    def test_rest_unknown(self, classifier):
        assert rest_error(classifier.http.get(f"{classifier.url}/models/other"), 404)
        assert rest_error(classifier.http.get(f"{classifier.url}/models/classifier/versions/9"), 404)

    def test_grpc(self, classifier):
        metadata = classifier.stub.ModelMetadata(pb.ModelMetadataRequest(name="classifier"))
        assert metadata.name == "classifier"
        assert list(metadata.versions) == ["3"]
        assert metadata.platform == "python"
        as_dicts = lambda tensors: [{"name": t.name, "datatype": t.datatype, "shape": list(t.shape)} for t in tensors]
        assert as_dicts(metadata.inputs) == self.EXPECTED_INPUTS
        assert as_dicts(metadata.outputs) == self.EXPECTED_OUTPUTS

    def test_grpc_unknown(self, classifier):
        grpc_error(lambda: classifier.stub.ModelMetadata(pb.ModelMetadataRequest(name="other")), grpc.StatusCode.NOT_FOUND)


class TestRouting:
    def test_unknown_model(self, echo):
        assert rest_error(echo.infer({"inputs": []}, path="/models/other/infer"), 404) == "Model not found"
        grpc_error(lambda: echo.grpc_infer(grpc_request("other", [])), grpc.StatusCode.NOT_FOUND)

    def test_method_not_allowed(self, echo):
        assert rest_error(echo.http.get(f"{echo.url}/models/echo/infer"), 405)

    def test_malformed_json(self, echo):
        assert rest_error(echo.infer('{"inputs": ['), 400) == "Invalid request format"
        assert rest_error(echo.infer('{"inputs": []} {}'), 400) == "Invalid request format"


# Invalid requests are rejected by the trigger, before the function runs.
REST_INVALID = [
    ("shape mismatch", {"name": "x", "datatype": "FP32", "shape": [2, 2], "data": [1, 2, 3]}, "holds 4 elements but 3"),
    ("missing shape", {"name": "x", "datatype": "FP32", "data": [1]}, "missing shape"),
    ("lower-case datatype", {"name": "x", "datatype": "fp32", "shape": [1], "data": [1]}, "upper-case"),
    ("unknown datatype", {"name": "x", "datatype": "FP8", "shape": [1], "data": [1]}, "unsupported datatype"),
    ("INT8 out of range", {"name": "x", "datatype": "INT8", "shape": [1], "data": [128]}, "out of range for INT8"),
    ("UINT64 negative", {"name": "x", "datatype": "UINT64", "shape": [1], "data": [-1]}, "out of range for UINT64"),
    ("fraction in INT32", {"name": "x", "datatype": "INT32", "shape": [1], "data": [1.5]}, "expected an integer"),
    ("string in FP32", {"name": "x", "datatype": "FP32", "shape": [1], "data": ["1.5"]}, "expected a number"),
    ("number in BOOL", {"name": "x", "datatype": "BOOL", "shape": [1], "data": [1]}, "expected a boolean"),
    ("number in BYTES", {"name": "x", "datatype": "BYTES", "shape": [1], "data": [1]}, "expected a string"),
    ("invalid base64", {"name": "x", "datatype": "BYTES", "shape": [1], "parameters": {"content_type": "base64"},
                        "data": ["%%%"]}, "invalid base64"),
    ("binary data extension", {"name": "x", "datatype": "FP32", "shape": [1], "parameters": {"binary_data_size": 4}},
     "binary data extension"),
]


@pytest.mark.parametrize("case,tensor,message", REST_INVALID, ids=[c[0] for c in REST_INVALID])
def test_rest_invalid_input(echo, case, tensor, message):
    assert message in rest_error(echo.infer({"inputs": [tensor]}), 400)


def raw_input(datatype, shape, raw):
    request = pb.ModelInferRequest(model_name="echo")
    request.inputs.add(name="x", datatype=datatype, shape=shape)
    request.raw_input_contents.append(raw)
    return request


def contents_input(datatype, shape, **contents):
    request = pb.ModelInferRequest(model_name="echo")
    request.inputs.add(name="x", datatype=datatype, shape=shape, contents=pb.InferTensorContents(**contents))
    return request


GRPC_INVALID = [
    ("contents shape mismatch", contents_input("FP32", [2, 2], fp32_contents=[1, 2, 3]), "holds 4 elements but 3"),
    ("raw shape mismatch", raw_input("FP32", [2], b"\0" * 4), "holds 2 elements but 1"),
    ("raw size not a multiple", raw_input("INT32", [1], b"\0" * 3), "not a multiple of 4"),
    ("lower-case datatype", contents_input("fp32", [1], fp32_contents=[1]), "upper-case"),
    ("INT8 out of range", contents_input("INT8", [1], int_contents=[200]), "out of range for INT8"),
    ("UINT16 out of range", contents_input("UINT16", [1], uint_contents=[70000]), "out of range for UINT16"),
    ("wrong contents field", contents_input("FP32", [1], int_contents=[1]), "do not match datatype"),
    ("FP16 in contents", contents_input("FP16", [1], fp32_contents=[1]), "must use raw_input_contents"),
    ("raw BYTES truncated", raw_input("BYTES", [1], struct.pack("<I", 10) + b"abc"), "exceeds"),
    ("raw BYTES count", raw_input("BYTES", [2], struct.pack("<I", 1) + b"a"), "holds 2 elements but 1"),
    ("no contents", pb.ModelInferRequest(model_name="echo", inputs=[
        pb.ModelInferRequest.InferInputTensor(name="x", datatype="FP32", shape=[1])]), "no contents"),
]


@pytest.mark.parametrize("case,request_message,message", GRPC_INVALID, ids=[c[0] for c in GRPC_INVALID])
def test_grpc_invalid_input(echo, case, request_message, message):
    assert message in grpc_error(lambda: echo.grpc_infer(request_message), grpc.StatusCode.INVALID_ARGUMENT)


def test_grpc_contents_and_raw_are_exclusive(echo):
    request = contents_input("FP32", [1], fp32_contents=[1])
    request.raw_input_contents.append(b"\0" * 4)
    assert "mutually exclusive" in grpc_error(lambda: echo.grpc_infer(request), grpc.StatusCode.INVALID_ARGUMENT)
