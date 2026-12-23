/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package tvm

// The datatypes of the Open Inference protocol towards a model: which of the
// fourteen a model can take and give, and how each crosses to the DLPack
// tensors of TVM, as packed tensors and as the JSON form.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// modelDatatype is a datatype a model can have, in its three names and with
// values at the ends of its range.
type modelDatatype struct {
	v2      string // name in the protocol
	tvm     string // name in metadata.json
	code    uint8  // DLPack type code
	bits    uint8
	json    string // boundary values, as the JSON form writes them
	raw     []byte // the same, packed
	decoded string // how the JSON form of an output writes them, where it differs
}

func packed(width int, values ...uint64) []byte {
	raw := make([]byte, 0, width*len(values))
	for _, value := range values {
		for shift := 0; shift < width; shift++ {
			raw = append(raw, byte(value>>(8*shift)))
		}
	}
	return raw
}

func modelDatatypes() []modelDatatype {
	f32 := func(value float32) uint64 { return uint64(math.Float32bits(value)) }
	return []modelDatatype{
		{v2: "INT8", tvm: "int8", code: dlInt, bits: 8, json: `[-128,-1,0,127]`, raw: packed(1, 0x80, 0xff, 0, 0x7f)},
		{v2: "INT16", tvm: "int16", code: dlInt, bits: 16, json: `[-32768,-1,0,32767]`, raw: packed(2, 0x8000, 0xffff, 0, 0x7fff)},
		{v2: "INT32", tvm: "int32", code: dlInt, bits: 32, json: `[-2147483648,-1,0,2147483647]`,
			raw: packed(4, 0x80000000, 0xffffffff, 0, 0x7fffffff)},
		{v2: "INT64", tvm: "int64", code: dlInt, bits: 64, json: `[-9223372036854775808,-9007199254740993,0,9223372036854775807]`,
			raw: packed(8, 0x8000000000000000, 0xffdfffffffffffff, 0, 0x7fffffffffffffff)},
		{v2: "UINT8", tvm: "uint8", code: dlUInt, bits: 8, json: `[0,1,128,255]`, raw: packed(1, 0, 1, 128, 255)},
		{v2: "UINT16", tvm: "uint16", code: dlUInt, bits: 16, json: `[0,1,32768,65535]`, raw: packed(2, 0, 1, 0x8000, 0xffff)},
		{v2: "UINT32", tvm: "uint32", code: dlUInt, bits: 32, json: `[0,1,2147483648,4294967295]`,
			raw: packed(4, 0, 1, 0x80000000, 0xffffffff)},
		{v2: "UINT64", tvm: "uint64", code: dlUInt, bits: 64, json: `[0,9007199254740993,9223372036854775808,18446744073709551615]`,
			raw: packed(8, 0, 0x0020000000000001, 0x8000000000000000, 0xffffffffffffffff)},
		{v2: "FP32", tvm: "float32", code: dlFloat, bits: 32,
			json:    `[0,1.5,-2.25,0.1,3.4028234663852886e+38,1e-45]`,
			decoded: `[0,1.5,-2.25,0.1,3.4028235e+38,1e-45]`,
			raw:     packed(4, 0, f32(1.5), f32(-2.25), f32(0.1), f32(math.MaxFloat32), f32(math.SmallestNonzeroFloat32))},
		{v2: "FP64", tvm: "float64", code: dlFloat, bits: 64,
			json: `[0,1.5,-2.25,0.1,1.7976931348623157e+308,5e-324]`,
			raw: packed(8, 0, math.Float64bits(1.5), math.Float64bits(-2.25), math.Float64bits(0.1),
				math.Float64bits(math.MaxFloat64), math.Float64bits(math.SmallestNonzeroFloat64))},
	}
}

// notForModels are the datatypes of the protocol that a model served here
// cannot have.
var notForModels = []string{"BOOL", "FP16", "BF16", "BYTES"}

func TestModelDatatypesAndTheProtocol(t *testing.T) {
	// the ten of the model and the four that are not are the fourteen of the protocol
	require.Len(t, modelDatatypes(), len(dtypeTable))
	require.Len(t, notForModels, 14-len(dtypeTable))
	for _, dt := range modelDatatypes() {
		info, known := dtypeTable[dt.v2]
		require.True(t, known, dt.v2)
		require.Equal(t, dtypeInfo{code: dt.code, bits: dt.bits, tvmName: dt.tvm}, info, dt.v2)

		code, bits, err := v2ToDLPack(dt.v2)
		require.NoError(t, err)
		require.Equal(t, [2]uint8{dt.code, dt.bits}, [2]uint8{code, bits}, dt.v2)
		name, err := dlpackToV2(int(dt.code), int(dt.bits))
		require.NoError(t, err)
		require.Equal(t, dt.v2, name)

		require.True(t, supportedTvmDtype(dt.tvm), dt.tvm)
		require.Equal(t, dt.v2, tensorSpec{Dtype: dt.tvm}.v2Datatype())
	}
	for _, name := range append([]string{"", "fp32", "float32", "FP8", "STRING"}, notForModels...) {
		_, _, err := v2ToDLPack(name)
		require.Error(t, err, name)
	}
	for _, name := range []string{"bool", "float16", "bfloat16", "object", "FP32", "int128", "uint1"} {
		require.False(t, supportedTvmDtype(name), name)
	}
	// a manifest of before dtypes were written is a float32 model
	require.Equal(t, "FP32", tensorSpec{}.v2Datatype())
	// what a model may give that the protocol side does not serve
	for _, pair := range [][2]int{{dlFloat, 16}, {dlInt, 1}, {dlUInt, 1}, {dlInt, 128}, {4, 16}, {6, 8}, {5, 64}} {
		_, err := dlpackToV2(pair[0], pair[1])
		require.Error(t, err, "%v", pair)
	}
}

// echo returns the tensors it is given.
func echo(inputs []Tensor) ([]Tensor, error) { return inputs, nil }

func modelOf(dt modelDatatype, count int64) modelMetadata {
	return modelMetadata{
		Entry:   "main",
		Inputs:  []tensorSpec{{Name: "x", Shape: []int64{count}, Dtype: dt.tvm}},
		Outputs: []tensorSpec{{Name: "y", Shape: []int64{count}, Dtype: dt.tvm}},
	}
}

// Packed tensors: the bytes of the client are the tensor of the model.
func TestEveryModelDatatypeAsATensor(t *testing.T) {
	for _, dt := range modelDatatypes() {
		t.Run(dt.v2, func(t *testing.T) {
			width := int(dt.bits) / 8
			count := int64(len(dt.raw) / width)
			engine := &fakeEngine{infer: echo}
			w := newTestWorkload(t, modelOf(dt, count), engine)

			inputs, outputs := w.ModelTensors()
			require.Equal(t, dt.v2, inputs[0].Datatype, "the metadata of the model in the names of the protocol")
			require.Equal(t, dt.v2, outputs[0].Datatype)

			response, err := w.Infer(context.Background(), &core.InferRequest{
				Inputs: []core.Tensor{{Name: "x", Datatype: dt.v2, Shape: []int64{count}, Raw: dt.raw}},
			})
			require.NoError(t, err)
			require.Equal(t, Tensor{Shape: []int64{count}, Code: dt.code, Bits: dt.bits, Data: dt.raw}, engine.inputs[0])
			require.Same(t, &dt.raw[0], &engine.inputs[0].Data[0], "not copied")
			require.Equal(t, core.Tensor{Name: "y", Datatype: dt.v2, Shape: []int64{count}, Raw: dt.raw}, response.Outputs[0])

			// the bytes must be whole elements, as many as the shape says
			for name, raw := range map[string][]byte{
				"one byte more": append(append([]byte{}, dt.raw...), 0), "one element fewer": dt.raw[:len(dt.raw)-width], "nothing": {},
			} {
				_, err := w.Infer(context.Background(), &core.InferRequest{
					Inputs: []core.Tensor{{Name: "x", Datatype: dt.v2, Shape: []int64{count}, Raw: raw}},
				})
				var invalid *core.InvalidInputError
				require.True(t, errors.As(err, &invalid), "%s: %v", name, err)
				require.ErrorContains(t, err, "bytes of "+dt.v2, name)
			}

			// another datatype than the model's, of the same size or not
			for _, other := range modelDatatypes() {
				if other.v2 == dt.v2 {
					continue
				}
				_, err := w.Infer(context.Background(), &core.InferRequest{
					Inputs: []core.Tensor{{Name: "x", Datatype: other.v2, Shape: []int64{count}, Raw: dt.raw}},
				})
				var invalid *core.InvalidInputError
				require.True(t, errors.As(err, &invalid), "%s for a %s model: %v", other.v2, dt.v2, err)
				require.ErrorContains(t, err, "expected datatype "+dt.v2+", got "+other.v2)
			}
		})
	}
}

func TestDatatypesAModelCannotTake(t *testing.T) {
	// a model that declares no inputs takes what it is given: only the datatype decides
	engine := &fakeEngine{infer: echo}
	w := newTestWorkload(t, modelMetadata{Entry: "main"}, engine)
	for _, datatype := range append([]string{"fp32", "FP8", "STRING"}, notForModels...) {
		_, err := w.Infer(context.Background(), &core.InferRequest{
			Inputs: []core.Tensor{{Name: "x", Datatype: datatype, Shape: []int64{1}, Raw: []byte{1, 0, 0, 0}}},
		})
		var invalid *core.InvalidInputError
		require.True(t, errors.As(err, &invalid), "%s: %v", datatype, err)
		require.Nil(t, engine.inputs, "the model must not run")

		_, err = w.Invoke(context.Background(), &core.Event{Body: []byte(
			fmt.Sprintf(`{"inputs":[{"name":"x","datatype":%q,"shape":[1],"data":[1]}]}`, datatype))})
		require.True(t, errors.As(err, &invalid), "%s in the JSON form: %v", datatype, err)
	}
	// without a datatype a tensor is FP32, as it has been
	_, err := w.Infer(context.Background(), &core.InferRequest{
		Inputs: []core.Tensor{{Name: "x", Shape: []int64{1}, Raw: fp32(1)}},
	})
	require.NoError(t, err)
	require.Equal(t, uint8(dlFloat), engine.inputs[0].Code)
	require.Equal(t, uint8(32), engine.inputs[0].Bits)
}

// A model is not given NaN or infinity, in either form.
func TestNonFiniteValuesDoNotReachAModel(t *testing.T) {
	for _, dt := range modelDatatypes() {
		if dt.code != dlFloat {
			continue
		}
		engine := &fakeEngine{infer: echo}
		w := newTestWorkload(t, modelOf(dt, 3), engine)
		for name, value := range map[string]float64{"NaN": math.NaN(), "infinity": math.Inf(1), "minus infinity": math.Inf(-1)} {
			raw := []byte{}
			for _, element := range []float64{1, 2, value} {
				if dt.bits == 32 {
					raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(float32(element)))
				} else {
					raw = binary.LittleEndian.AppendUint64(raw, math.Float64bits(element))
				}
			}
			_, err := w.Infer(context.Background(), &core.InferRequest{
				Inputs: []core.Tensor{{Name: "x", Datatype: dt.v2, Shape: []int64{3}, Raw: raw}},
			})
			var invalid *core.InvalidInputError
			require.True(t, errors.As(err, &invalid), "%s %s: %v", dt.v2, name, err)
			require.ErrorContains(t, err, "element 2 must be finite")
			require.Nil(t, engine.inputs, "the model must not run")
		}
		// a NaN with another payload, and the largest finite values
		quiet := packed(int(dt.bits)/8, 0x7fc00001, 0, 0)
		largest := packed(4, uint64(math.Float32bits(math.MaxFloat32)), uint64(math.Float32bits(-math.MaxFloat32)), 0x007fffff)
		if dt.bits == 64 {
			quiet = packed(8, 0xfff8000000000001, 0, 0)
			largest = packed(8, math.Float64bits(math.MaxFloat64), math.Float64bits(-math.MaxFloat64), 0x000fffffffffffff)
		}
		_, err := w.Infer(context.Background(), &core.InferRequest{
			Inputs: []core.Tensor{{Name: "x", Datatype: dt.v2, Shape: []int64{3}, Raw: quiet}},
		})
		require.ErrorContains(t, err, "element 0 must be finite", dt.v2)
		_, err = w.Infer(context.Background(), &core.InferRequest{
			Inputs: []core.Tensor{{Name: "x", Datatype: dt.v2, Shape: []int64{3}, Raw: largest}},
		})
		require.NoError(t, err, dt.v2)

		for _, element := range []string{`"NaN"`, `"Infinity"`, `1e999`, `null`, `true`, `"1"`} {
			_, err := w.Invoke(context.Background(), &core.Event{Body: []byte(
				fmt.Sprintf(`{"inputs":[{"name":"x","datatype":%q,"shape":[3],"data":[1,2,%s]}]}`, dt.v2, element))})
			var invalid *core.InvalidInputError
			require.True(t, errors.As(err, &invalid), "%s %s in the JSON form: %v", dt.v2, element, err)
		}
	}
}

// The JSON form: numbers are packed for the model, and its outputs written
// back, digit by digit.
func TestEveryModelDatatypeInTheJSONForm(t *testing.T) {
	for _, dt := range modelDatatypes() {
		t.Run(dt.v2, func(t *testing.T) {
			count := int64(len(dt.raw) / (int(dt.bits) / 8))
			engine := &fakeEngine{infer: echo}
			w := newTestWorkload(t, modelOf(dt, count), engine)
			for form, data := range map[string]string{"flat": dt.json, "nested": "[" + dt.json + "]"} {
				response, err := w.Invoke(context.Background(), &core.Event{Body: []byte(
					fmt.Sprintf(`{"id":"j1","inputs":[{"name":"x","datatype":%q,"shape":[%d],"data":%s}]}`, dt.v2, count, data))})
				require.NoError(t, err, form)
				require.Equal(t, dt.raw, engine.inputs[0].Data, "%s: the numbers, packed", form)
				require.Equal(t, dt.code, engine.inputs[0].Code)
				require.Equal(t, dt.bits, engine.inputs[0].Bits)

				var answer struct {
					ID      string `json:"id"`
					Outputs []struct {
						Name     string          `json:"name"`
						Datatype string          `json:"datatype"`
						Shape    []int64         `json:"shape"`
						Data     json.RawMessage `json:"data"`
					} `json:"outputs"`
				}
				require.NoError(t, json.Unmarshal(response.Body, &answer))
				require.Equal(t, "j1", answer.ID)
				require.Equal(t, "y", answer.Outputs[0].Name)
				require.Equal(t, dt.v2, answer.Outputs[0].Datatype)
				require.Equal(t, []int64{count}, answer.Outputs[0].Shape)
				written := dt.json
				if dt.decoded != "" {
					written = dt.decoded
				}
				require.Equal(t, written, string(answer.Outputs[0].Data), form)
			}
		})
	}
}

// An output of a datatype that is not served is the fault of the model, not
// of the request.
func TestAnOutputOfADatatypeThatIsNotServed(t *testing.T) {
	engine := &fakeEngine{infer: func(inputs []Tensor) ([]Tensor, error) {
		return []Tensor{{Shape: []int64{1}, Code: dlFloat, Bits: 16, Data: []byte{0, 0x3c}}}, nil
	}}
	w := newTestWorkload(t, vectorModel, engine)
	_, err := w.Infer(context.Background(), &core.InferRequest{
		Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}},
	})
	require.ErrorContains(t, err, "unsupported output dtype")
	var invalid *core.InvalidInputError
	require.False(t, errors.As(err, &invalid))
	_, err = w.Invoke(context.Background(), &core.Event{Body: []byte(`{"inputs":[{"name":"x","datatype":"FP32","shape":[1,3],"data":[1,2,3]}]}`)})
	require.ErrorContains(t, err, "unsupported output dtype")
	require.False(t, errors.As(err, &invalid))
}

// Outputs are named after the model's, or by their position.
func TestOutputsOfEveryDatatypeInOneAnswer(t *testing.T) {
	engine := &fakeEngine{infer: func([]Tensor) ([]Tensor, error) {
		outputs := []Tensor{}
		for _, dt := range modelDatatypes() {
			outputs = append(outputs, Tensor{Shape: []int64{int64(len(dt.raw) / (int(dt.bits) / 8))}, Code: dt.code, Bits: dt.bits, Data: dt.raw})
		}
		return outputs, nil
	}}
	w := newTestWorkload(t, vectorModel, engine)
	response, err := w.Infer(context.Background(), &core.InferRequest{
		Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}},
	})
	require.NoError(t, err)
	for i, dt := range modelDatatypes() {
		// the datatype of an output is that of the tensor the model gave, not of the metadata
		require.Equal(t, dt.v2, response.Outputs[i].Datatype)
		require.Equal(t, dt.raw, response.Outputs[i].Raw)
		if i == 0 {
			require.Equal(t, "y", response.Outputs[i].Name)
		} else {
			require.Equal(t, fmt.Sprintf("output_%d", i), response.Outputs[i].Name)
		}
	}
}
