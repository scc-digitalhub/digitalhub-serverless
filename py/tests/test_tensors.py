# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""The tensors of an inference request in Python: what a handler holds for the
JSON the gateway writes, and what the worker writes for what a handler answers.

The gateway side of the same conversions is tested in
pkg/iface/openinference, and both together in cmd/dhgateway."""

import json
import math

import pytest

from dhserverless import convert, loader
from dhserverless.types import Response, decode_body


def body_of(text):
    return decode_body(text.encode("utf-8"), "application/json")


def tensor(datatype, data, shape="[1]"):
    request = body_of('{"inputs":[{"name":"x","datatype":"%s","shape":%s,"data":%s}]}' % (datatype, shape, data))
    return request["inputs"][0]["data"]


def test_integers_are_exact_at_any_width():
    data = tensor("INT64", "[-9223372036854775808,-9007199254740993,9223372036854775807]")
    assert data == [-2 ** 63, -(2 ** 53) - 1, 2 ** 63 - 1]
    assert all(type(value) is int for value in data)
    assert tensor("UINT64", "[18446744073709551615]") == [2 ** 64 - 1]


def test_floats_the_gateway_writes_are_floats():
    # as the gateway writes floats that came in a binary form: always with a
    # fraction or an exponent
    data = tensor("FP32", "[0.0,-0.0,3.0,0.1,1e-45,3.4028235e+38,1e+21]")
    assert all(type(value) is float for value in data)
    assert math.copysign(1.0, data[1]) == -1.0, "the sign of zero"
    assert data[2:4] == [3.0, 0.1]


def test_a_number_without_a_fraction_is_an_int():
    # JSON has one kind of number, Python two: this is what a REST client gets
    # for an integer it writes into a float tensor
    data = tensor("FP32", "[3,-0,2.5]")
    assert [type(value) for value in data] == [int, int, float]
    assert data == [3, 0, 2.5]


def test_booleans_and_text():
    assert tensor("BOOL", "[true,false]") == [True, False]
    assert all(type(value) is bool for value in tensor("BOOL", "[true,false]"))
    assert tensor("BYTES", '["h\\u00e9llo","","日本語","a\\"b"]') == ["héllo", "", "日本語", 'a"b']


def test_nesting_is_kept():
    assert tensor("INT32", "[[1,2],[3,4]]", "[2,2]") == [[1, 2], [3, 4]]
    assert tensor("INT32", "7", "[]") == 7
    assert tensor("INT32", "[]", "[0]") == []


def test_the_names_of_non_finite_values_are_strings():
    # a REST client names them so; float() and numpy read the names
    data = tensor("FP64", '["NaN","Infinity","-Infinity",1.5]')
    assert data[:3] == ["NaN", "Infinity", "-Infinity"]
    values = [float(value) for value in data]
    assert math.isnan(values[0]) and values[1] == math.inf and values[2] == -math.inf


def test_an_event_of_an_inference_has_the_request_as_a_dict():
    header = {
        "t": "event", "id": "1", "kind": "openinference", "name": "model", "method": "POST",
        "path": "/v2/models/m/infer", "content_type": "application/json", "ts": 1767225600000,
        "headers": {"X-Model-Name": "m", "X-Protocol": "grpc"}, "fields": {"threshold": 0.5, "top": 3, "big": 2 ** 64 - 1},
    }
    event = loader.build_event(header, b'{"id":"r1","inputs":[{"name":"x","datatype":"UINT8","shape":[2],"data":[0,255]}]}')
    assert type(event.body) is dict
    assert event.body["inputs"][0]["data"] == [0, 255]
    assert event.headers["X-Model-Name"] == "m", "text, not bytes"
    assert event.fields == {"threshold": 0.5, "top": 3, "big": 2 ** 64 - 1}


def answered(output):
    status, content_type, _, body = convert.to_response(output)
    return status, content_type, body.decode("utf-8")


def outputs(datatype, data):
    return {"outputs": [{"name": "y", "datatype": datatype, "shape": [len(data)], "data": data}]}


def test_python_values_are_written_as_the_gateway_reads_them():
    _, content_type, text = answered(outputs("INT64", [-2 ** 63, 2 ** 63 - 1]))
    assert content_type == "application/json"
    assert "[-9223372036854775808, 9223372036854775807]" in text
    assert "[18446744073709551616]" in answered(outputs("UINT64", [2 ** 64]))[2], "Python has no widest integer: the gateway refuses it"
    assert "[1.0, 2.5, -0.0, 5e-324, 1e+22]" in answered(outputs("FP64", [1.0, 2.5, -0.0, 5e-324, 1e22]))[2]
    assert "[true, false]" in answered(outputs("BOOL", [True, False]))[2]
    assert "[1.5, 2.5]" in answered(outputs("FP32", (1.5, 2.5)))[2], "a tuple is an array"
    # text is escaped, and is the same text when read
    text = answered(outputs("BYTES", ["héllo", "日本語"]))[2]
    assert json.loads(text)["outputs"][0]["data"] == ["héllo", "日本語"]


def test_non_finite_floats_are_written_as_bare_words():
    # not JSON, but what Python writes: the gateway reads them as the names
    text = answered(outputs("FP32", [float("nan"), float("inf"), float("-inf")]))[2]
    assert "[NaN, Infinity, -Infinity]" in text


def test_every_form_of_an_answer_carries_the_same_json():
    answer = outputs("INT32", [1, 2])
    text = json.dumps(answer)
    for output, content_type in [
        (answer, "application/json"),
        (Response(body=answer, content_type="application/json"), "application/json"),
        (Response(body=text, content_type="application/json"), "application/json"),
        (Response(body=text.encode("utf-8"), content_type="application/json"), "application/json"),
        ((200, answer), "application/json"),
        (text, "text/plain"),
        (text.encode("utf-8"), "text/plain"),
    ]:
        status, written_type, written = answered(output)
        assert (status, written_type) == (200, content_type)
        assert json.loads(written) == answer


def test_what_is_not_json_fails_in_the_function():
    with pytest.raises(TypeError):
        convert.to_response(outputs("BYTES", [b"abc"]))

    class Array(object):
        """Stands for a numpy array or scalar: an object json does not know."""

    with pytest.raises(TypeError):
        convert.to_response(outputs("FP32", Array()))
    with pytest.raises(TypeError):
        convert.to_response(outputs("FP32", [Array()]))


def test_numpy_arrays_of_every_datatype():
    numpy = pytest.importorskip("numpy")
    dtypes = {
        "BOOL": ("bool", "[true,false]"), "INT8": ("int8", "[-128,127]"), "INT16": ("int16", "[-32768,32767]"),
        "INT32": ("int32", "[-2147483648,2147483647]"), "INT64": ("int64", "[-9223372036854775808,9223372036854775807]"),
        "UINT8": ("uint8", "[0,255]"), "UINT16": ("uint16", "[0,65535]"), "UINT32": ("uint32", "[0,4294967295]"),
        "UINT64": ("uint64", "[0,18446744073709551615]"), "FP16": ("float16", "[1.5,-2.0]"),
        "FP32": ("float32", "[0.1,-0.0]"), "FP64": ("float64", "[0.1,5e-324]"),
    }
    for datatype, (dtype, data) in dtypes.items():
        array = numpy.asarray(tensor(datatype, data, "[2]"), dtype=dtype)
        assert str(array.dtype) == dtype
        # tolist() gives Python values, which are JSON; the values are those of the array
        back = numpy.asarray(json.loads(answered(outputs(datatype, array.tolist()))[2])["outputs"][0]["data"], dtype=dtype)
        assert back.tobytes() == array.tobytes(), datatype
    # the names of non-finite values are read by numpy
    array = numpy.asarray(tensor("FP32", '["NaN","Infinity",1.0]', "[3]"), dtype="float32")
    assert numpy.isnan(array[0]) and numpy.isinf(array[1]) and array[2] == 1.0
    # an out of range value is an error of numpy, not a wrapped value
    with pytest.raises(OverflowError):
        numpy.asarray([300], dtype="int8")
