# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
# SPDX-License-Identifier: Apache-2.0

"""Compiles the models of the TVM end-to-end tests.

    pip install apache-tvm==<version of the runtime>     # needs g++ to link
    python compile_model.py <directory> <target triple> <TVM git commit>

It writes three models, each a model.so and a metadata.json as tvm+compile
writes them:

    <directory>/tiny        y = 2x + 1 and s = sum(x), on one FP32 input of shape [1, 4]
    <directory>/datatypes   one input and one output of shape [2] for each datatype
                            a model can have; each output is its input plus one
    <directory>/increment   y = x + 1 on one FP32 input of shape [4]: the model the
                            tests of the binding itself run (TVM_TEST_MODEL)

The triple is that of the machine that serves the models
(aarch64-unknown-linux-gnu, x86_64-unknown-linux-gnu); the commit is the one
the gateway was built for.
"""
import json
import os
import sys

import tvm
from tvm.script import ir as I
from tvm.script import relax as R

DTYPES = ["int8", "int16", "int32", "int64", "uint8", "uint16", "uint32", "uint64", "float32", "float64"]


@I.ir_module
class Tiny:
    @R.function
    def main(x: R.Tensor((1, 4), "float32")) -> R.Tuple(R.Tensor((1, 4), "float32"), R.Tensor((1,), "float32")):
        with R.dataflow():
            y = R.add(R.multiply(x, R.const(2.0, "float32")), R.const(1.0, "float32"))
            s = R.sum(x, axis=1)
            R.output(y, s)
        return (y, s)


@I.ir_module
class Increment:
    @R.function
    def main(x: R.Tensor((4,), "float32")) -> R.Tensor((4,), "float32"):
        with R.dataflow():
            y = R.add(x, R.const(1.0, "float32"))
            R.output(y)
        return y


@I.ir_module
class Datatypes:
    @R.function
    def main(
        in_int8: R.Tensor((2,), "int8"),
        in_int16: R.Tensor((2,), "int16"),
        in_int32: R.Tensor((2,), "int32"),
        in_int64: R.Tensor((2,), "int64"),
        in_uint8: R.Tensor((2,), "uint8"),
        in_uint16: R.Tensor((2,), "uint16"),
        in_uint32: R.Tensor((2,), "uint32"),
        in_uint64: R.Tensor((2,), "uint64"),
        in_float32: R.Tensor((2,), "float32"),
        in_float64: R.Tensor((2,), "float64"),
    ):
        with R.dataflow():
            out_int8 = R.add(in_int8, R.const(1, "int8"))
            out_int16 = R.add(in_int16, R.const(1, "int16"))
            out_int32 = R.add(in_int32, R.const(1, "int32"))
            out_int64 = R.add(in_int64, R.const(1, "int64"))
            out_uint8 = R.add(in_uint8, R.const(1, "uint8"))
            out_uint16 = R.add(in_uint16, R.const(1, "uint16"))
            out_uint32 = R.add(in_uint32, R.const(1, "uint32"))
            out_uint64 = R.add(in_uint64, R.const(1, "uint64"))
            out_float32 = R.add(in_float32, R.const(1, "float32"))
            out_float64 = R.add(in_float64, R.const(1, "float64"))
            R.output(out_int8, out_int16, out_int32, out_int64, out_uint8, out_uint16, out_uint32, out_uint64, out_float32, out_float64)
        return (out_int8, out_int16, out_int32, out_int64, out_uint8, out_uint16, out_uint32, out_uint64, out_float32, out_float64)


def write(directory, module, inputs, outputs, triple, commit):
    os.makedirs(directory, exist_ok=True)
    target = {"kind": "llvm", "mtriple": triple}
    tvm.compile(module, target=tvm.target.Target(target)).export_library(os.path.join(directory, "model.so"))
    metadata = {
        "entry": "main", "inputs": inputs, "outputs": outputs,
        "target": json.dumps(target), "target_triple": triple,
        "tvm_version": tvm.__version__, "tvm_git_commit": commit,
    }
    with open(os.path.join(directory, "metadata.json"), "w") as output:
        json.dump(metadata, output, indent=1)


directory, triple, commit = sys.argv[1], sys.argv[2], sys.argv[3]
write(os.path.join(directory, "tiny"), Tiny,
      [{"name": "x", "shape": [1, 4], "dtype": "float32"}],
      [{"name": "y", "shape": [1, 4], "dtype": "float32"}, {"name": "s", "shape": [1], "dtype": "float32"}],
      triple, commit)
write(os.path.join(directory, "datatypes"), Datatypes,
      [{"name": "in_" + dtype, "shape": [2], "dtype": dtype} for dtype in DTYPES],
      [{"name": "out_" + dtype, "shape": [2], "dtype": dtype} for dtype in DTYPES],
      triple, commit)
write(os.path.join(directory, "increment"), Increment,
      [{"name": "x", "shape": [4], "dtype": "float32"}],
      [{"name": "y", "shape": [4], "dtype": "float32"}],
      triple, commit)
print("compiled with TVM", tvm.__version__)
