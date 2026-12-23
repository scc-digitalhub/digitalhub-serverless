/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package tvm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// fakeEngine stands for the Relax VM: it records what it is given and answers
// as infer says.
type fakeEngine struct {
	infer  func(inputs []Tensor) ([]Tensor, error)
	inputs []Tensor
	closed bool
}

func (e *fakeEngine) Infer(inputs []Tensor) ([]Tensor, error) {
	e.inputs = inputs
	return e.infer(inputs)
}

func (e *fakeEngine) Close() { e.closed = true }

// doubling returns each FP32 input with its values doubled.
func doubling(inputs []Tensor) ([]Tensor, error) {
	outputs := make([]Tensor, len(inputs))
	for i, in := range inputs {
		data := make([]byte, len(in.Data))
		for offset := 0; offset+4 <= len(in.Data); offset += 4 {
			value := math.Float32frombits(binary.LittleEndian.Uint32(in.Data[offset:]))
			binary.LittleEndian.PutUint32(data[offset:], math.Float32bits(2*value))
		}
		outputs[i] = Tensor{Shape: in.Shape, Code: in.Code, Bits: in.Bits, Data: data}
	}
	return outputs, nil
}

// newTestWorkload starts a workload on an engine, as New does after it has
// read the model.
func newTestWorkload(t *testing.T, metadata modelMetadata, engine *fakeEngine) *Workload {
	t.Helper()
	w := newWorkload()
	w.metadata, w.backend = metadata, "cpu"
	require.NoError(t, w.start(func(string, string, string) (Engine, error) { return engine, nil }, "model.so", 1))
	t.Cleanup(func() { w.Close(context.Background()) }) // nolint: errcheck
	return w
}

func fp32(values ...float32) []byte {
	raw := make([]byte, 4*len(values))
	for i, value := range values {
		binary.LittleEndian.PutUint32(raw[4*i:], math.Float32bits(value))
	}
	return raw
}

var vectorModel = modelMetadata{
	Entry:   "main",
	Inputs:  []tensorSpec{{Name: "x", Shape: []int64{1, 3}, Dtype: "float32"}},
	Outputs: []tensorSpec{{Name: "y", Shape: []int64{1, 3}, Dtype: "float32"}},
}

func TestInferPassesTypedTensorsToTheModel(t *testing.T) {
	engine := &fakeEngine{infer: doubling}
	w := newTestWorkload(t, vectorModel, engine)
	raw := fp32(1, 2, 3)

	response, err := w.Infer(context.Background(), &core.InferRequest{
		ID: "r1", ModelName: "model", ModelVersion: "1",
		Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: raw}},
	})
	require.NoError(t, err)
	require.Equal(t, "r1", response.ID)
	require.Len(t, response.Outputs, 1)
	require.Equal(t, core.Tensor{Name: "y", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(2, 4, 6)}, response.Outputs[0])
	// the bytes of the request reach the model as they are, without a copy
	require.Same(t, &raw[0], &engine.inputs[0].Data[0])
}

func TestInferRejectsTensorsThatDoNotMatchTheModel(t *testing.T) {
	engine := &fakeEngine{infer: func([]Tensor) ([]Tensor, error) {
		t.Error("an invalid request must not reach the model")
		return nil, nil
	}}
	w := newTestWorkload(t, vectorModel, engine)
	valid := core.Tensor{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}
	for name, edit := range map[string]func(*core.Tensor){
		"too few bytes":      func(t *core.Tensor) { t.Raw = t.Raw[:8] },
		"too many bytes":     func(t *core.Tensor) { t.Raw = append(t.Raw, 0, 0, 0, 0) },
		"wrong datatype":     func(t *core.Tensor) { t.Datatype = "INT32" },
		"wrong shape":        func(t *core.Tensor) { t.Shape = []int64{3, 1} },
		"wrong rank":         func(t *core.Tensor) { t.Shape = []int64{3} },
		"negative dimension": func(t *core.Tensor) { t.Shape = []int64{-1, 3} },
	} {
		input := valid
		input.Raw = append([]byte(nil), valid.Raw...)
		edit(&input)
		_, err := w.Infer(context.Background(), &core.InferRequest{Inputs: []core.Tensor{input}})
		var invalid *core.InvalidInputError
		require.ErrorAs(t, err, &invalid, name)
	}
	_, err := w.Infer(context.Background(), &core.InferRequest{Inputs: []core.Tensor{valid, valid}})
	var invalid *core.InvalidInputError
	require.ErrorAs(t, err, &invalid, "two tensors for a model with one input")
}

func TestInferOrdersTensorsByName(t *testing.T) {
	engine := &fakeEngine{infer: func(inputs []Tensor) ([]Tensor, error) { return inputs, nil }}
	w := newTestWorkload(t, modelMetadata{Inputs: []tensorSpec{
		{Name: "x", Shape: []int64{1}, Dtype: "float32"},
		{Name: "y", Shape: []int64{2}, Dtype: "int32"},
	}}, engine)
	x := core.Tensor{Name: "x", Datatype: "FP32", Shape: []int64{1}, Raw: fp32(1)}
	y := core.Tensor{Name: "y", Datatype: "INT32", Shape: []int64{2}, Raw: make([]byte, 8)}

	_, err := w.Infer(context.Background(), &core.InferRequest{Inputs: []core.Tensor{y, x}})
	require.NoError(t, err)
	require.Len(t, engine.inputs, 2)
	require.Equal(t, []int64{1}, engine.inputs[0].Shape, "x comes first, as the model declares it")
	require.Equal(t, []int64{2}, engine.inputs[1].Shape)
}

func TestInvokeServesTheJSONForm(t *testing.T) {
	w := newTestWorkload(t, vectorModel, &fakeEngine{infer: doubling})
	response, err := w.Invoke(context.Background(), &core.Event{
		Body: []byte(`{"id": "r2", "inputs": [{"name": "x", "datatype": "FP32", "shape": [1, 3], "data": [1, 2.5, -3]}]}`),
	})
	require.NoError(t, err)
	require.Equal(t, 200, response.StatusCode)
	require.Equal(t, "application/json", response.ContentType)
	var decoded struct {
		ID      string `json:"id"`
		Outputs []struct {
			Name     string    `json:"name"`
			Datatype string    `json:"datatype"`
			Shape    []int64   `json:"shape"`
			Data     []float64 `json:"data"`
		} `json:"outputs"`
	}
	require.NoError(t, json.Unmarshal(response.Body, &decoded))
	require.Equal(t, "r2", decoded.ID)
	require.Len(t, decoded.Outputs, 1)
	require.Equal(t, "y", decoded.Outputs[0].Name)
	require.Equal(t, "FP32", decoded.Outputs[0].Datatype)
	require.Equal(t, []float64{2, 5, -6}, decoded.Outputs[0].Data)

	_, err = w.Invoke(context.Background(), &core.Event{Body: []byte(`{not json`)})
	var invalid *core.InvalidInputError
	require.ErrorAs(t, err, &invalid)
}

func TestAFailureOfTheModelIsNotAnInvalidInput(t *testing.T) {
	failure := errors.New("the VM failed")
	w := newTestWorkload(t, vectorModel, &fakeEngine{infer: func([]Tensor) ([]Tensor, error) { return nil, failure }})
	_, err := w.Infer(context.Background(), &core.InferRequest{
		Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}},
	})
	require.ErrorIs(t, err, failure)
	var invalid *core.InvalidInputError
	require.False(t, errors.As(err, &invalid))
}

func TestOneInferenceAtATimeAndWaitingCallsCanGiveUp(t *testing.T) {
	release := make(chan struct{})
	running := make(chan struct{}, 4)
	w := newTestWorkload(t, vectorModel, &fakeEngine{infer: func(inputs []Tensor) ([]Tensor, error) {
		running <- struct{}{}
		<-release
		return inputs, nil
	}})
	request := &core.InferRequest{Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}}}

	first := make(chan error, 1)
	go func() {
		_, err := w.Infer(context.Background(), request)
		first <- err
	}()
	<-running

	// the model is busy: a second call waits, and gives up with its context
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := w.Infer(ctx, request)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, running, 0, "the model must not run two inferences at the same time")

	close(release)
	require.NoError(t, <-first)
}

func TestEachWorkerRunsItsOwnCopyOfTheModel(t *testing.T) {
	release := make(chan struct{})
	running := make(chan struct{}, 4)
	var mu sync.Mutex
	var engines []*fakeEngine
	w := newWorkload()
	w.metadata, w.backend = vectorModel, "cpu"
	require.NoError(t, w.start(func(string, string, string) (Engine, error) {
		engine := &fakeEngine{infer: func(inputs []Tensor) ([]Tensor, error) {
			running <- struct{}{}
			<-release
			return inputs, nil
		}}
		mu.Lock()
		engines = append(engines, engine)
		mu.Unlock()
		return engine, nil
	}, "model.so", 2))
	require.Len(t, engines, 2)
	request := &core.InferRequest{Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}}}

	// two inferences run at the same time, the third waits for a copy
	done := make(chan error, 3)
	for range 3 {
		go func() {
			_, err := w.Infer(context.Background(), request)
			done <- err
		}()
	}
	<-running
	<-running
	select {
	case <-running:
		t.Fatal("A third inference runs with two copies of the model")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for range 3 {
		require.NoError(t, <-done)
	}

	require.NoError(t, w.Close(context.Background()))
	for _, engine := range engines {
		require.True(t, engine.closed)
	}
}

func TestACopyThatDoesNotLoadClosesTheOthers(t *testing.T) {
	var mu sync.Mutex
	var loaded []*fakeEngine
	w := newWorkload()
	w.metadata, w.backend = vectorModel, "cpu"
	err := w.start(func(string, string, string) (Engine, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(loaded) == 2 {
			return nil, errors.New("out of memory")
		}
		engine := &fakeEngine{infer: doubling}
		loaded = append(loaded, engine)
		return engine, nil
	}, "model.so", 3)
	require.ErrorContains(t, err, "out of memory")
	require.Len(t, loaded, 2)
	for _, engine := range loaded {
		require.True(t, engine.closed)
	}
}

func TestCloseReleasesTheModel(t *testing.T) {
	engine := &fakeEngine{infer: doubling}
	w := newTestWorkload(t, vectorModel, engine)
	require.NoError(t, w.Ready(context.Background()))
	require.NoError(t, w.Close(context.Background()))
	require.True(t, engine.closed)
	require.Error(t, w.Ready(context.Background()))
	_, err := w.Infer(context.Background(), &core.InferRequest{
		Inputs: []core.Tensor{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}, Raw: fp32(1, 2, 3)}},
	})
	require.ErrorIs(t, err, core.ErrShutdown)
	require.NoError(t, w.Close(context.Background()), "closing twice is harmless")
}

func TestModelTensorsComeFromTheMetadata(t *testing.T) {
	w := newTestWorkload(t, vectorModel, &fakeEngine{infer: doubling})
	inputs, outputs := w.ModelTensors()
	require.Equal(t, []core.TensorDef{{Name: "x", Datatype: "FP32", Shape: []int64{1, 3}}}, inputs)
	require.Equal(t, []core.TensorDef{{Name: "y", Datatype: "FP32", Shape: []int64{1, 3}}}, outputs)
}

func TestWithoutTheBuildTagThereIsNoEngine(t *testing.T) {
	if Available {
		t.Skip("this build has TVM")
	}
	_, err := NewEngine("model.so", "main", "cpu")
	require.ErrorContains(t, err, "built without TVM")
}
