# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handler of the end-to-end tests of tensors.

It says what a Python function finds in an inference request, tensor by
tensor, and it answers in the forms a function may answer in. The request
parameter "reply" selects the answer.
"""

import json


def _flatten(data):
    if isinstance(data, list):
        for item in data:
            yield from _flatten(item)
    else:
        yield data


def _depth(data):
    depth = 0
    while isinstance(data, list):
        depth += 1
        if not data:
            break
        data = data[0]
    return depth


def _described(tensor):
    """The tensor as it came, with what Python holds for it in its parameters:
    the types of the elements, and the elements themselves, floats in the
    hexadecimal form that names a double exactly."""
    flat = list(_flatten(tensor["data"]))
    parameters = dict(tensor.get("parameters") or {})
    parameters["py_types"] = ",".join(sorted({type(value).__name__ for value in flat}))
    parameters["py_values"] = json.dumps(
        [value.hex() if isinstance(value, float) else value for value in flat], ensure_ascii=False)
    parameters["py_depth"] = _depth(tensor["data"])
    parameters["py_shape"] = json.dumps(tensor["shape"])
    return {
        "name": tensor["name"], "datatype": tensor["datatype"], "shape": tensor["shape"],
        "data": tensor["data"], "parameters": parameters,
    }


def _answer(event, request):
    return {
        "id": request.get("id", ""),
        "outputs": [_described(tensor) for tensor in request["inputs"]],
        "parameters": {
            "py_body": type(request).__name__,
            "py_content_type": event.content_type,
            "py_method": event.method,
            "py_path": event.path,
            "py_model": "%s:%s" % (event.headers.get("X-Model-Name"), event.headers.get("X-Model-Version")),
            "py_protocol": event.headers.get("X-Protocol", "rest"),
            "py_request_id": event.headers.get("X-Request-ID", ""),
            "py_fields": json.dumps(event.fields, sort_keys=True),
            "py_requested": json.dumps([output.get("name") for output in request.get("outputs") or []]),
        },
    }


# numpy dtypes of the datatypes of the protocol; bfloat16 has none
NUMPY = {
    "BOOL": "bool", "INT8": "int8", "INT16": "int16", "INT32": "int32", "INT64": "int64",
    "UINT8": "uint8", "UINT16": "uint16", "UINT32": "uint32", "UINT64": "uint64",
    "FP16": "float16", "FP32": "float32", "FP64": "float64", "BF16": "float32", "BYTES": "object",
}


def _with_numpy(context, event, request):
    """As a function that computes with numpy does: an array of the dtype of
    the tensor and of its shape, and tolist() for the answer."""
    try:
        import numpy
    except ImportError:
        return context.Response(body="numpy is not installed", headers={}, content_type="text/plain", status_code=501)
    outputs = []
    for tensor in request["inputs"]:
        array = numpy.asarray(tensor["data"], dtype=NUMPY[tensor["datatype"]]).reshape(tensor["shape"])
        parameters = dict(tensor.get("parameters") or {})
        parameters["np_dtype"] = str(array.dtype)
        parameters["np_shape"] = json.dumps(list(array.shape))
        outputs.append({
            "name": tensor["name"], "datatype": tensor["datatype"], "shape": list(array.shape),
            "data": array.tolist(), "parameters": parameters,
        })
    return {"outputs": outputs}


def _numpy_objects(context, event, request):
    """What does not work: numpy objects are not JSON."""
    import numpy
    return {"outputs": [{"name": "y", "datatype": "FP32", "shape": [2], "data": numpy.asarray([1.0, 2.0], dtype="float32")}]}


def _numpy_scalars(context, event, request):
    import numpy
    return {"outputs": [{"name": "y", "datatype": "FP32", "shape": [1], "data": [numpy.float32(1.5)]}]}


def _one(datatype, data, shape=None, parameters=None):
    output = {"name": "y", "datatype": datatype, "data": data}
    if shape is not None:
        output["shape"] = shape
    if parameters:
        output["parameters"] = parameters
    return {"outputs": [output]}


REPLIES = {
    "describe": lambda context, event, request: _answer(event, request),
    # the forms of the answer itself
    "response_str": lambda context, event, request: context.Response(
        body=json.dumps(_answer(event, request)), headers={}, content_type="application/json", status_code=200),
    "response_bytes": lambda context, event, request: context.Response(
        body=json.dumps(_answer(event, request)).encode("utf-8"), headers={}, content_type="application/json", status_code=200),
    "response_dict": lambda context, event, request: context.Response(
        body=_answer(event, request), headers={}, content_type="application/json", status_code=200),
    "text": lambda context, event, request: json.dumps(_answer(event, request)),
    "bytes": lambda context, event, request: json.dumps(_answer(event, request)).encode("utf-8"),
    "tuple": lambda context, event, request: (200, _answer(event, request)),
    # with numpy
    "numpy": _with_numpy,
    "numpy_objects": _numpy_objects,
    "numpy_scalars": _numpy_scalars,
    # values as Python has them
    "ints_for_floats": lambda *_: _one("FP32", [1, -2, 0], [3]),
    "floats_for_ints": lambda *_: _one("INT32", [1.0, -2.0, 0.0], [3]),
    "fraction_for_int": lambda *_: _one("INT32", [1.5], [1]),
    "bools_for_ints": lambda *_: _one("INT32", [True, False], [2]),
    "ints_for_bools": lambda *_: _one("BOOL", [1, 0], [2]),
    "bools": lambda *_: _one("BOOL", [True, False], [2]),
    "big_ints": lambda *_: {"outputs": [
        {"name": "signed", "datatype": "INT64", "shape": [2], "data": [-2 ** 63, 2 ** 63 - 1]},
        {"name": "unsigned", "datatype": "UINT64", "shape": [2], "data": [0, 2 ** 64 - 1]},
    ]},
    "too_big": lambda *_: _one("UINT64", [2 ** 64], [1]),
    "out_of_range": lambda *_: _one("INT8", [200], [1]),
    "non_finite": lambda *_: _one("FP32", [float("nan"), float("inf"), float("-inf"), 1.0], [4]),
    "non_finite_named": lambda *_: _one("FP64", ["NaN", "Infinity", "-Infinity", 1.0], [4]),
    "non_finite_int": lambda *_: _one("INT32", [float("nan")], [1]),
    "tiny_and_huge": lambda *_: _one("FP64", [5e-324, 1.7976931348623157e308, -0.0, 1e22, 0.1 + 0.2], [5]),
    "tuple_data": lambda *_: _one("FP32", (1.5, 2.5), [2]),
    # shapes
    "nested": lambda *_: _one("FP64", [[[1.0], [2.0]], [[3.0], [4.0]]], [2, 2, 1]),
    "scalar": lambda *_: _one("INT32", 7, []),
    "no_shape": lambda *_: _one("INT32", [1, 2, 3]),
    "empty_tensor": lambda *_: _one("FP32", [], [0]),
    "wrong_count": lambda *_: _one("FP32", [1.0, 2.0], [3]),
    "ragged": lambda *_: _one("FP32", [[1.0, 2.0, 3.0], [4.0]], [2, 2]),
    # text and bytes
    "strings": lambda *_: _one("BYTES", ["héllo", "", "日本語"], [3]),
    "base64": lambda *_: _one("BYTES", ["/wD+", "gA=="], [2], {"content_type": "base64"}),
    "python_bytes": lambda *_: _one("BYTES", [b"abc"], [1]),
    "numbers_for_strings": lambda *_: _one("BYTES", [1, 2], [2]),
    # answers that are not an inference response
    "no_outputs": lambda *_: {"outputs": []},
    "none": lambda *_: None,
    "not_json": lambda *_: "done",
    "unknown_datatype": lambda *_: _one("FLOAT", [1.0], [1]),
    "lower_case_datatype": lambda *_: _one("fp32", [1.0], [1]),
    "status": lambda context, *_: context.Response(
        body="the model is not loaded", headers={}, content_type="text/plain", status_code=503),
}


def _raise(*_):
    raise ValueError("the input makes no sense")


REPLIES["raise"] = _raise


def describe(context, event):
    request = event.body
    reply = (request.get("parameters") or {}).get("reply", "describe")
    return REPLIES[reply](context, event, request)
