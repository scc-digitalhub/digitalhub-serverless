#
# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0
#
"""
The linear classifier, a numpy model, served over REST and gRPC, and used from
Triton's own clients (tritonclient) to check interoperability.

Expected values come from the example's predict(): these tests check that the
transport delivers exactly what the model computed.
"""

import sys

import grpc
import numpy as np
import pytest

from helpers import (OPENINFERENCE_DIR, grpc_output, grpc_request, python_parameters, rest_output, rest_tensor,
                     triton_grpc_infer, require_triton_grpc)

sys.path.insert(0, str(OPENINFERENCE_DIR / "examples" / "linear_classifier"))
import classifier as model  # noqa: E402

OUTPUTS = ["logits", "probabilities", "label", "label_name"]
FEATURES = np.array(
    [[5.1, 3.5, 1.4, 0.2], [6.2, 2.9, 4.3, 1.3], [7.7, 3.0, 6.1, 2.3], [5.0, 2.0, 3.5, 1.0], [6.9, 3.1, 5.4, 2.1]],
    dtype=np.float32,
)


def expected(features=FEATURES, temperature=1.0):
    logits, probabilities, labels = model.predict(features, temperature)
    return {
        "logits": logits,
        "probabilities": probabilities,
        "label": labels,
        "label_name": np.array([model.LABELS[i].encode() for i in labels], dtype=np.object_),
    }


def assert_prediction(received, temperature=1.0, names=OUTPUTS):
    reference = expected(temperature=temperature)
    assert set(received) == set(names)
    for name in names:
        actual, wanted = received[name], reference[name]
        assert actual.shape == wanted.shape, name
        if name == "label_name":
            assert [bytes(e) for e in actual] == list(wanted)
        else:
            assert actual.dtype == wanted.dtype, name
            np.testing.assert_allclose(actual, wanted, rtol=1e-6, err_msg=name)


def test_model_distinguishes_the_samples():
    assert sorted(set(expected()["label"].tolist())) == [0, 1, 2]


@pytest.mark.parametrize("nested", [False, True])
def test_rest(classifier, nested):
    tensor = rest_tensor("features", "FP32", FEATURES)
    if nested:
        tensor["data"] = FEATURES.tolist()
    response = classifier.infer({"id": "r1", "inputs": [tensor]})
    assert response.status_code == 200, response.text
    body = response.json()
    assert body["id"] == "r1" and body["model_name"] == "classifier" and body["model_version"] == "3"
    assert body["parameters"] == {"temperature": 1.0}
    # numpy results are written nested (ndarray.tolist()), as the function returned them
    assert body["outputs"][0]["data"][0] == pytest.approx(expected()["logits"][0].tolist())
    assert_prediction({name: rest_output(body, name) for name in OUTPUTS})


@pytest.mark.parametrize("raw", [False, True])
def test_grpc(classifier, raw):
    response = classifier.grpc_infer(grpc_request("classifier", [("features", "FP32", FEATURES)], raw=raw))
    # FP16 probabilities only fit raw contents, so the whole reply is raw.
    assert len(response.raw_output_contents) == len(OUTPUTS)
    assert [o.datatype for o in response.outputs] == ["FP32", "FP16", "INT64", "BYTES"]
    assert_prediction({name: grpc_output(response, name) for name in OUTPUTS})


def test_grpc_requested_outputs_without_fp16_use_typed_contents(classifier):
    names = ["logits", "label"]
    response = classifier.grpc_infer(grpc_request("classifier", [("features", "FP32", FEATURES)], outputs=names))
    assert [o.name for o in response.outputs] == names
    assert not response.raw_output_contents
    assert_prediction({name: grpc_output(response, name) for name in names}, names=names)


def test_rest_requested_outputs(classifier):
    response = classifier.infer({"inputs": [rest_tensor("features", "FP32", FEATURES)], "outputs": [{"name": "label"}]})
    assert response.status_code == 200, response.text
    assert [o["name"] for o in response.json()["outputs"]] == ["label"]


def test_temperature_parameter(classifier):
    request = grpc_request("classifier", [("features", "FP32", FEATURES)], parameters={"temperature": 0.5})
    response = classifier.grpc_infer(request)
    assert python_parameters(response.parameters) == {"temperature": 0.5}
    assert response.parameters["temperature"].WhichOneof("parameter_choice") == "double_param"
    assert_prediction({name: grpc_output(response, name) for name in OUTPUTS}, temperature=0.5)


class TestModelErrors:
    """The model rejects what the trigger cannot know is wrong for it."""

    def test_wrong_feature_count(self, classifier):
        features = np.ones((2, 3), dtype=np.float32)
        message = "'features' must have shape [N, 4], got [2, 3]"
        response = classifier.infer({"inputs": [rest_tensor("features", "FP32", features)]})
        assert response.status_code == 400 and response.json() == {"error": message}
        with pytest.raises(grpc.RpcError) as error:
            classifier.grpc_infer(grpc_request("classifier", [("features", "FP32", features)]))
        assert error.value.code() == grpc.StatusCode.INVALID_ARGUMENT and error.value.details() == message

    def test_missing_input(self, classifier):
        response = classifier.infer({"inputs": [rest_tensor("other", "FP32", FEATURES)]})
        assert response.status_code == 400 and response.json() == {"error": "missing input 'features'"}

    def test_invalid_temperature(self, classifier):
        with pytest.raises(grpc.RpcError) as error:
            classifier.grpc_infer(grpc_request("classifier", [("features", "FP32", FEATURES)],
                                               parameters={"temperature": -1.0}))
        assert error.value.code() == grpc.StatusCode.INVALID_ARGUMENT


class TestTritonClient:
    """Triton's clients: the gRPC one always sends raw_input_contents and reads
    raw_output_contents; the HTTP one sends JSON when binary_data is off."""

    def test_grpc(self, classifier):
        require_triton_grpc()
        result = triton_grpc_infer(classifier.grpc_target, "classifier", [("features", "FP32", FEATURES)], "triton-grpc")
        assert result["live"] and result["ready"] and result["model_ready"]
        assert [o["datatype"] for o in result["metadata"]["outputs"]] == ["FP32", "FP16", "INT64", "BYTES"]
        assert result["id"] == "triton-grpc"
        assert result["parameters"] == {"temperature": {"doubleParam": 1.0}}
        assert_prediction(result["outputs"])

    def test_http(self, classifier):
        tritonhttp = pytest.importorskip("tritonclient.http")
        client = tritonhttp.InferenceServerClient(f"127.0.0.1:{classifier.rest_port}")
        assert client.is_server_live() and client.is_model_ready("classifier")
        assert client.get_model_metadata("classifier")["versions"] == ["3"]

        features = tritonhttp.InferInput("features", list(FEATURES.shape), "FP32")
        features.set_data_from_numpy(FEATURES, binary_data=False)
        outputs = [tritonhttp.InferRequestedOutput(name, binary_data=False) for name in OUTPUTS]
        result = client.infer("classifier", [features], outputs=outputs)
        received = {name: result.as_numpy(name) for name in OUTPUTS}
        # Triton's HTTP client returns JSON BYTES as str
        received["label_name"] = np.array([e.encode() for e in received["label_name"]], dtype=np.object_)
        assert_prediction(received)
        client.close()

    def test_http_binary_data_extension_is_rejected(self, classifier):
        tritonhttp = pytest.importorskip("tritonclient.http")
        from tritonclient.utils import InferenceServerException

        client = tritonhttp.InferenceServerClient(f"127.0.0.1:{classifier.rest_port}")
        features = tritonhttp.InferInput("features", list(FEATURES.shape), "FP32")
        features.set_data_from_numpy(FEATURES)  # binary_data=True by default
        with pytest.raises(InferenceServerException, match="binary data extension is not supported"):
            client.infer("classifier", [features])
        client.close()
