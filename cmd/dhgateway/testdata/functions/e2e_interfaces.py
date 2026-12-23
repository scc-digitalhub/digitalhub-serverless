# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Handlers of the end-to-end tests of the openinference and extproc interfaces."""

import json


def double(context, event):
    """An inference: the request in the JSON form of the protocol, whatever
    the client spoke, and the answer in the same form."""
    request = event.body
    tensor = request["inputs"][0]
    if tensor["data"][0] < 0:
        raise ValueError("negative input")
    return context.Response(
        body=json.dumps({
            "id": request.get("id", ""),
            "model_name": event.headers["X-Model-Name"],
            "model_version": event.headers["X-Model-Version"],
            "outputs": [{
                "name": "output", "datatype": tensor["datatype"], "shape": tensor["shape"],
                "data": [2 * value for value in tensor["data"]],
            }],
        }),
        headers={},
        content_type="application/json",
        status_code=200,
    )


def guard(context, event):
    """An ext_proc function, written as they are today: header values are
    bytes, and the phase of the exchange is one of them."""
    phase = event.headers.get("processing-phase").decode("utf-8")
    text = event.body.decode("utf-8")
    if phase == "2":
        if "forbidden" in text:
            return context.Response(body="blocked by the guard", headers={"X-Processing-Status": 403},
                                    content_type="text/plain", status_code=200)
        return text + " - preprocessed by " + event.headers.get("x-user", b"nobody").decode("utf-8")
    if phase == "5":
        return text + " - postprocessed"
    return ""
