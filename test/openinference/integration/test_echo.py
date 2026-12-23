#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
Round trips through the echo service: whatever a client sends must come back
unchanged, for every datatype, over REST and over gRPC with typed contents and
with raw contents.
"""

import math
from concurrent.futures import ThreadPoolExecutor

import grpc
import numpy as np
import pytest

from helpers import array, grpc_output, grpc_request, python_parameters, rest_output, rest_tensor

# Boundary values of each datatype, as [2, n] arrays so the echo nests them.
VALUES = {
    "BOOL": [[True, False, True], [False, False, True]],
    "INT8": [[-128, -1, 0], [1, 2, 127]],
    "INT16": [[-32768, -1, 0], [1, 2, 32767]],
    "INT32": [[-(2**31), -1, 0], [1, 2, 2**31 - 1]],
    "INT64": [[-(2**63), -1, 0], [1, 2**53 + 1, 2**63 - 1]],
    "UINT8": [[0, 1, 127], [128, 254, 255]],
    "UINT16": [[0, 1, 2], [255, 256, 65535]],
    "UINT32": [[0, 1, 2], [2**31, 2**32 - 2, 2**32 - 1]],
    "UINT64": [[0, 1, 2**53 + 1], [2**63, 2**64 - 2, 2**64 - 1]],
    "FP16": [[1.0, -2.5, 65504.0], [2**-14, 2**-24, -0.0]],
    "BF16": [[1.0, -3.0, 256.0], [2**-126, 3.3895313892515355e38, 0.5]],
    "FP32": [[1.5, -0.1, 3.4028234663852886e38], [1.1754943508222875e-38, 1e-45, 16777217.0]],
    "FP64": [[0.1, -1e-300, 1.7976931348623157e308], [5e-324, 2**53 + 1.0, math.pi]],
    "BYTES": [[b"hello", "wörld".encode(), b""], ["日本".encode(), b"a b", b"\"quoted\""]],
}
DATATYPES = list(VALUES)
# FP16 and BF16 have no typed field in InferTensorContents.
CONTENTS_DATATYPES = [d for d in DATATYPES if d not in ("FP16", "BF16")]


def assert_same(actual, expected, datatype):
    assert actual.shape == expected.shape
    if datatype == "BYTES":
        assert [bytes(e) for e in actual.reshape(-1)] == [bytes(e) for e in expected.reshape(-1)]
    else:
        assert actual.dtype == expected.dtype
        np.testing.assert_array_equal(actual, expected)


@pytest.mark.parametrize("datatype", DATATYPES)
def test_rest_round_trip(echo, datatype):
    sent = array(VALUES[datatype], datatype)
    response = echo.infer({"id": f"rest-{datatype}", "inputs": [rest_tensor("x", datatype, sent)]})
    assert response.status_code == 200, response.text
    body = response.json()
    assert body["id"] == f"rest-{datatype}"
    assert body["model_name"] == "echo" and body["model_version"] == "1"
    assert_same(rest_output(body, "x"), sent, datatype)


@pytest.mark.parametrize("datatype", CONTENTS_DATATYPES)
def test_grpc_contents_round_trip(echo, datatype):
    sent = array(VALUES[datatype], datatype)
    response = echo.grpc_infer(grpc_request("echo", [("x", datatype, sent)], request_id=f"grpc-{datatype}"))
    assert response.id == f"grpc-{datatype}"
    assert not response.raw_output_contents, "typed requests get typed contents back"
    assert response.outputs[0].datatype == datatype
    assert_same(grpc_output(response, "x"), sent, datatype)


@pytest.mark.parametrize("datatype", DATATYPES)
def test_grpc_raw_round_trip(echo, datatype):
    sent = array(VALUES[datatype], datatype)
    response = echo.grpc_infer(grpc_request("echo", [("x", datatype, sent)], raw=True))
    assert len(response.raw_output_contents) == 1, "raw requests get raw contents back"
    assert_same(grpc_output(response, "x"), sent, datatype)


@pytest.mark.parametrize("datatype", ["FP16", "BF16"])
def test_half_precision_with_other_datatypes(echo, datatype):
    """FP16/BF16 fit only in raw contents; every output of that reply is raw."""
    sent = array(VALUES[datatype], datatype)
    response = echo.grpc_infer(grpc_request("echo", [("x", datatype, sent), ("y", "INT32", np.int32([7]))], raw=True))
    assert len(response.raw_output_contents) == 2
    assert_same(grpc_output(response, "x"), sent, datatype)
    assert_same(grpc_output(response, "y"), np.int32([7]), "INT32")


def test_mixed_datatypes_in_one_request(echo):
    tensors = [(f"t{i}", d, array(VALUES[d], d)) for i, d in enumerate(CONTENTS_DATATYPES)]
    response = echo.grpc_infer(grpc_request("echo", tensors))
    assert [o.name for o in response.outputs] == [name for name, _, _ in tensors]
    for name, datatype, sent in tensors:
        assert_same(grpc_output(response, name), sent, datatype)


@pytest.mark.parametrize("shape", [[], [0], [2, 0], [1, 1, 1, 1]])
@pytest.mark.parametrize("protocol", ["rest", "grpc", "grpc-raw"])
def test_scalar_empty_and_high_rank_shapes(echo, shape, protocol):
    sent = np.arange(math.prod(shape), dtype=np.float32).reshape(shape) + 0.5
    if protocol == "rest":
        response = echo.infer({"inputs": [rest_tensor("x", "FP32", sent)]})
        assert response.status_code == 200, response.text
        received = rest_output(response.json(), "x")
    else:
        response = echo.grpc_infer(grpc_request("echo", [("x", "FP32", sent)], raw=protocol == "grpc-raw"))
        assert list(response.outputs[0].shape) == shape
        received = grpc_output(response, "x")
    assert_same(received, sent, "FP32")


def test_rest_nested_and_scalar_data_forms(echo):
    response = echo.infer({"inputs": [
        {"name": "nested", "datatype": "INT64", "shape": [2, 2], "data": [[1, 2], [3, 4]]},
        {"name": "scalar", "datatype": "FP64", "shape": [], "data": 2.5},
    ]})
    assert response.status_code == 200, response.text
    assert_same(rest_output(response.json(), "nested"), np.int64([[1, 2], [3, 4]]), "INT64")
    assert_same(rest_output(response.json(), "scalar"), np.float64(2.5).reshape([]), "FP64")


class TestBinaryBytes:
    BINARY = np.array([b"\x00\xff\xfe", b"text", bytes(range(256))], dtype=np.object_)

    @pytest.mark.parametrize("raw", [False, True])
    def test_grpc(self, echo, raw):
        response = echo.grpc_infer(grpc_request("echo", [("x", "BYTES", self.BINARY)], raw=raw))
        assert_same(grpc_output(response, "x"), self.BINARY, "BYTES")
        assert "content_type" not in response.outputs[0].parameters, "gRPC carries decoded bytes"

    def test_rest(self, echo):
        response = echo.infer({"inputs": [rest_tensor("x", "BYTES", self.BINARY, binary=True)]})
        assert response.status_code == 200, response.text
        output = response.json()["outputs"][0]
        assert output["parameters"] == {"content_type": "base64"}
        assert_same(rest_output(response.json(), "x"), self.BINARY, "BYTES")


class TestParameters:
    SENT = {"temperature": 0.7, "count": -5, "seed": 2**64 - 1, "stream": True, "label": "naïve", "big": 2**63 - 1}

    def test_grpc(self, echo):
        response = echo.grpc_infer(grpc_request("echo", [("x", "INT32", np.int32([1]))], parameters=self.SENT))
        assert python_parameters(response.parameters) == self.SENT
        kinds = {k: v.WhichOneof("parameter_choice") for k, v in response.parameters.items()}
        assert kinds == {"temperature": "double_param", "count": "int64_param", "seed": "uint64_param",
                         "stream": "bool_param", "label": "string_param", "big": "int64_param"}

    def test_rest(self, echo):
        response = echo.infer({"parameters": self.SENT, "inputs": [rest_tensor("x", "INT32", np.int32([1]))]})
        assert response.status_code == 200, response.text
        assert response.json()["parameters"] == self.SENT

    def test_tensor_parameters_reach_the_function(self, echo):
        request = grpc_request("echo", [("x", "INT32", np.int32([1]))])
        request.inputs[0].parameters["note"].string_param = "kept"
        response = echo.grpc_infer(request)
        assert response.outputs[0].parameters["note"].string_param == "kept"


class TestNonFiniteOutputs:
    """numpy.log yields -inf and nan. The function writes them as Python does,
    as the bare words NaN and -Infinity; the interface reads them, gives gRPC
    clients the IEEE values and REST clients the strings of the protocol."""

    SENT = [0.0, -1.0, 1.0, math.e]

    @pytest.mark.parametrize("datatype", ["FP16", "FP32", "FP64"])
    def test_grpc(self, echo, datatype):
        sent = array(self.SENT, datatype)
        request = grpc_request("echo", [("x", datatype, sent)], raw=datatype == "FP16", parameters={"op": "log"})
        received = grpc_output(echo.grpc_infer(request), "x")
        assert received[0] == -np.inf and np.isnan(received[1]) and received[2] == 0
        assert received[3] == pytest.approx(1, rel=1e-3)

    def test_rest(self, echo):
        response = echo.infer({"parameters": {"op": "log"}, "inputs": [rest_tensor("x", "FP64", np.float64(self.SENT))]})
        assert response.status_code == 200, response.text
        assert response.json()["outputs"][0]["data"][:3] == ["-Infinity", "NaN", 0.0]

    def test_rest_non_finite_strings_as_input(self, echo):
        response = echo.infer({"inputs": [{"name": "x", "datatype": "FP32", "shape": [3],
                                           "data": ["NaN", "Infinity", "-Infinity"]}]})
        assert response.status_code == 200, response.text
        received = rest_output(response.json(), "x")
        assert np.isnan(received[0]) and received[1] == np.inf and received[2] == -np.inf


class TestFunctionErrors:
    REQUEST_TENSORS = [("x", "FP32", np.float32([1]))]

    def test_error_response_grpc(self, echo):
        with pytest.raises(grpc.RpcError) as error:
            echo.grpc_infer(grpc_request("echo", self.REQUEST_TENSORS, parameters={"op": "bad_request"}))
        assert error.value.code() == grpc.StatusCode.INVALID_ARGUMENT
        assert error.value.details() == "bad request requested by the client"

    def test_error_response_rest(self, echo):
        response = echo.infer({"parameters": {"op": "bad_request"}, "inputs": []})
        assert response.status_code == 400
        assert response.json() == {"error": "bad request requested by the client"}

    def test_exception_grpc(self, echo):
        with pytest.raises(grpc.RpcError) as error:
            echo.grpc_infer(grpc_request("echo", self.REQUEST_TENSORS, parameters={"op": "raise"}))
        assert error.value.code() == grpc.StatusCode.INTERNAL
        assert "failure requested by the client" in error.value.details()

    def test_exception_rest(self, echo):
        response = echo.infer({"parameters": {"op": "raise"}, "inputs": []})
        assert response.status_code == 500
        assert "failure requested by the client" in response.json()["error"]

    def test_numpy_scalars_are_rejected_not_zeroed(self, echo):
        with pytest.raises(grpc.RpcError) as error:
            echo.grpc_infer(grpc_request("echo", self.REQUEST_TENSORS, parameters={"op": "numpy_scalars"}))
        # a numpy scalar is not JSON: the answer of the function cannot be written
        assert error.value.code() == grpc.StatusCode.INTERNAL
        assert "float32 is not JSON serializable" in error.value.details()
        response = echo.infer({"parameters": {"op": "numpy_scalars"}, "inputs": [rest_tensor("x", "FP32", np.float32([1]))]})
        assert response.status_code == 500
        assert "float32 is not JSON serializable" in response.json()["error"]

    def test_service_recovers_after_errors(self, echo):
        response = echo.grpc_infer(grpc_request("echo", self.REQUEST_TENSORS))
        assert_same(grpc_output(response, "x"), np.float32([1]), "FP32")


@pytest.mark.parametrize("raw", [False, True])
def test_large_tensor_over_grpc(echo, raw):
    """1x3x640x640 FP32 is ~4.9MB, above grpc-go's 4MB default receive limit."""
    sent = np.random.default_rng(0).standard_normal((1, 3, 640, 640), dtype=np.float32)
    assert_same(grpc_output(echo.grpc_infer(grpc_request("echo", [("x", "FP32", sent)], raw=raw)), "x"), sent, "FP32")


def test_large_tensor_over_rest(echo):
    sent = np.random.default_rng(1).standard_normal((1, 3, 224, 224), dtype=np.float32)
    response = echo.infer({"inputs": [rest_tensor("x", "FP32", sent)]})
    assert response.status_code == 200
    assert_same(rest_output(response.json(), "x"), sent, "FP32")


def test_concurrent_requests_on_both_protocols(echo):
    """More requests than workers: they queue for a free worker and each gets its own answer."""

    def call(i):
        sent = np.full((4, 8), i, dtype=np.int64)
        if i % 2:
            response = echo.infer({"id": str(i), "inputs": [rest_tensor("x", "INT64", sent)]})
            assert response.status_code == 200, response.text
            assert response.json()["id"] == str(i)
            received = rest_output(response.json(), "x")
        else:
            response = echo.grpc_infer(grpc_request("echo", [("x", "INT64", sent)], raw=i % 4 == 0, request_id=str(i)))
            assert response.id == str(i)
            received = grpc_output(response, "x")
        assert_same(received, sent, "INT64")

    with ThreadPoolExecutor(max_workers=16) as pool:
        list(pool.map(call, range(64)))
