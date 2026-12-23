/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

// Package tvm is the workload that serves a compiled TVM Relax model.so inside
// the gateway. It takes inference requests in two forms: typed tensors, which
// reach the model without any JSON, and the JSON form of the Open Inference
// protocol v2.
//
// The model runs in-process through cgo (package tvmrelax), which needs a
// gateway built with the tvm tag; see NewEngine.
package tvm

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"sync"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/openinference"
)

const defaultModelDir = "/shared/model"

// Tensor contains host bytes for a row-major tensor. Data holds raw
// little-endian element bytes for the DLPack dtype (Code, Bits).
type Tensor struct {
	Shape []int64
	Code  uint8
	Bits  uint8
	Data  []byte
}

// Engine runs a loaded model. It is not safe for concurrent use and must be
// called on the thread that loaded it.
type Engine interface {
	Infer(inputs []Tensor) ([]Tensor, error)
	Close()
}

// Loader loads the model at modelPath for the given entry function and
// backend ("cpu" or "cuda").
type Loader func(modelPath, entry, backend string) (Engine, error)

// Options configure the workload.
type Options struct {
	// ModelDir holds model.so and metadata.json. Default: TVM_MODEL_DIR, else
	// /shared/model.
	ModelDir string
	// NumThreads sizes the thread pool of TVM; zero leaves TVM_NUM_THREADS, or
	// TVM's own default of every core.
	NumThreads int
	// Workers is the number of copies of the model. Each runs one inference
	// at a time, on its own thread. Default 1.
	Workers int
	// Load loads the model. Default: NewEngine, the Relax VM.
	Load   Loader
	Logger *slog.Logger
}

// The Relax VM (and every tvm-ffi handle) is not thread-safe, so one dedicated
// goroutine (modelLoop) owns each copy of the model on a single OS thread; a
// call hands its work over jobCh to whichever copy is free and waits on respCh
// (actor pattern, as the rust worker does).
type inferJob struct {
	inputs []Tensor
	respCh chan inferResult
}

type inferResult struct {
	outputs []Tensor
	err     error
}

// Workload is a core.Workload that also takes typed tensors and reports the
// tensors of its model.
type Workload struct {
	metadata modelMetadata
	backend  string
	jobCh    chan inferJob // a call -> a modelLoop
	quit     chan struct{} // closed by Close: no call is accepted any more
	stopped  chan struct{} // closed when every modelLoop has returned
	closing  sync.Once
}

var (
	_ core.Workload               = (*Workload)(nil)
	_ core.TensorInvoker          = (*Workload)(nil)
	_ core.TensorMetadataProvider = (*Workload)(nil)
)

// New loads the model, once per worker, and starts their inference loops.
func New(opts Options) (*Workload, error) {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Load == nil {
		opts.Load = NewEngine
	}
	modelDir := opts.ModelDir
	if modelDir == "" {
		modelDir = os.Getenv("TVM_MODEL_DIR")
	}
	if modelDir == "" {
		modelDir = defaultModelDir
	}
	if opts.NumThreads > 0 {
		// TVM reads it when its thread pool starts, at the first inference
		os.Setenv("TVM_NUM_THREADS", strconv.Itoa(opts.NumThreads)) // nolint: errcheck
	}

	w := newWorkload()
	metaRaw, err := os.ReadFile(filepath.Join(modelDir, "metadata.json"))
	if err != nil {
		return nil, fmt.Errorf("failed to read metadata.json in %s: %w", modelDir, err)
	}
	if err := json.Unmarshal(metaRaw, &w.metadata); err != nil {
		return nil, fmt.Errorf("failed to parse metadata.json: %w", err)
	}
	if w.metadata.Entry == "" {
		w.metadata.Entry = "main"
	}
	for _, tensors := range [][]tensorSpec{w.metadata.Inputs, w.metadata.Outputs} {
		for _, t := range tensors {
			if t.Dtype != "" && !supportedTvmDtype(t.Dtype) {
				return nil, fmt.Errorf("model tensor %q declares dtype %q: not supported by this serve image (FP16/others deferred)", t.Name, t.Dtype)
			}
		}
	}

	modelPath := filepath.Join(modelDir, "model.so")
	w.backend, err = validateModelCompatibility(w.metadata, modelPath)
	if err != nil {
		return nil, fmt.Errorf("incompatible TVM model: %w", err)
	}

	if err := w.start(opts.Load, modelPath, opts.Workers); err != nil {
		return nil, fmt.Errorf("failed to load TVM model: %w", err)
	}

	opts.Logger.Info("TVM model loaded",
		"modelDir", modelDir, "entry", w.metadata.Entry, "workers", max(opts.Workers, 1),
		"backend", w.backend, "deviceID", 0,
		"inputs", len(w.metadata.Inputs), "outputs", len(w.metadata.Outputs),
		"tvmNumThreads", os.Getenv("TVM_NUM_THREADS"))
	return w, nil
}

func newWorkload() *Workload {
	return &Workload{jobCh: make(chan inferJob), quit: make(chan struct{}), stopped: make(chan struct{})}
}

// start loads the copies of the model, each on the thread that will run it
// (VM/ffi handles are not thread-safe), and returns when all are loaded. If
// one fails, the others are closed.
func (w *Workload) start(load Loader, modelPath string, copies int) error {
	copies = max(copies, 1)
	ready := make(chan error, copies)
	var loops sync.WaitGroup
	for range copies {
		loops.Add(1)
		go func() {
			defer loops.Done()
			w.modelLoop(load, modelPath, ready)
		}()
	}
	go func() {
		loops.Wait()
		close(w.stopped)
	}()
	var failed error
	for range copies {
		if err := <-ready; err != nil && failed == nil {
			failed = err
		}
	}
	if failed != nil {
		w.closing.Do(func() { close(w.quit) })
		<-w.stopped
	}
	return failed
}

// ModelTensors reports the signature the model itself declares in
// metadata.json. The openinference interface advertises it instead of the
// tensors declared in the configuration, which otherwise have to repeat, and
// can contradict, the model. Implements core.TensorMetadataProvider.
func (w *Workload) ModelTensors() (inputs, outputs []core.TensorDef) {
	return toTensorDefs(w.metadata.Inputs), toTensorDefs(w.metadata.Outputs)
}

func toTensorDefs(specs []tensorSpec) []core.TensorDef {
	defs := make([]core.TensorDef, 0, len(specs))
	for _, s := range specs {
		defs = append(defs, core.TensorDef{
			Name:               s.Name,
			Datatype:           s.v2Datatype(),
			Shape:              s.Shape,
			Scale:              s.Scale,
			ZeroPoint:          s.ZeroPoint,
			QuantizedDimension: s.QuantizedDimension,
		})
	}
	return defs
}

// modelLoop pins itself to one OS thread (the ffi ABI requires all calls on the
// same thread), loads the model, reports on `ready`, then serves jobs one at a time.
func (w *Workload) modelLoop(load Loader, modelPath string, ready chan error) {
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()

	model, err := load(modelPath, w.metadata.Entry, w.backend)
	ready <- err
	if err != nil {
		return
	}
	defer model.Close()

	for {
		select {
		case job := <-w.jobCh:
			outs, inferErr := model.Infer(job.inputs)
			job.respCh <- inferResult{outputs: outs, err: inferErr}
		case <-w.quit:
			return
		}
	}
}

// run hands the inputs to the model loop and waits for the outputs. A call
// whose context ends while it waits for the model is abandoned; one that the
// model is already running is waited for, because the VM cannot be interrupted.
func (w *Workload) run(ctx context.Context, inputs []Tensor) ([]Tensor, error) {
	job := inferJob{inputs: inputs, respCh: make(chan inferResult, 1)}
	select {
	case <-w.quit:
		return nil, core.ErrShutdown
	default:
	}
	select {
	case w.jobCh <- job:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.quit:
		return nil, core.ErrShutdown
	}
	res := <-job.respCh
	if res.err != nil {
		return nil, fmt.Errorf("inference failed: %w", res.err)
	}
	return res.outputs, nil
}

// Ready implements core.Workload: the model was loaded by New.
func (w *Workload) Ready(context.Context) error {
	select {
	case <-w.quit:
		return errors.New("the TVM model is closed")
	case <-w.stopped:
		return errors.New("the TVM model is closed")
	default:
		return nil
	}
}

// Close implements core.Workload: it ends the model loop and releases the model.
func (w *Workload) Close(ctx context.Context) error {
	w.closing.Do(func() { close(w.quit) })
	select {
	case <-w.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Infer implements core.TensorInvoker: the tensors reach the model as they
// are, without the JSON form.
func (w *Workload) Infer(ctx context.Context, req *core.InferRequest) (*core.InferResponse, error) {
	inputs, err := w.typedInputs(req.Inputs)
	if err != nil {
		return nil, &core.InvalidInputError{Err: err}
	}
	outputs, err := w.run(ctx, inputs)
	if err != nil {
		return nil, err
	}
	response := &core.InferResponse{ID: req.ID, ModelName: req.ModelName, ModelVersion: req.ModelVersion,
		Outputs: make([]core.Tensor, len(outputs))}
	for i, o := range outputs {
		name := w.outputName(i)
		datatype, err := dlpackToV2(int(o.Code), int(o.Bits))
		if err != nil {
			return nil, fmt.Errorf("output %q: %w", name, err)
		}
		response.Outputs[i] = core.Tensor{Name: name, Datatype: datatype, Shape: o.Shape, Raw: o.Data}
	}
	return response, nil
}

func (w *Workload) outputName(index int) string {
	if index < len(w.metadata.Outputs) && w.metadata.Outputs[index].Name != "" {
		return w.metadata.Outputs[index].Name
	}
	return fmt.Sprintf("output_%d", index)
}

// typedInputs checks typed tensors against the model and orders them as the
// model takes them. The checks guard the FFI copy: a tensor whose bytes do
// not match its shape would make it read past the buffer.
func (w *Workload) typedInputs(in []core.Tensor) ([]Tensor, error) {
	if w.metadata.Inputs != nil && len(in) != len(w.metadata.Inputs) {
		return nil, fmt.Errorf("expected %d input tensor(s), got %d", len(w.metadata.Inputs), len(in))
	}
	names := make([]string, len(in))
	for i := range in {
		names[i] = in[i].Name
	}
	order := inputOrder(names, w.metadata.Inputs)
	out := make([]Tensor, 0, len(in))
	for position, index := range order {
		t := &in[index]
		datatype := t.Datatype
		if datatype == "" {
			datatype = "FP32" // default when a client omits it
		}
		if err := w.checkSignature(position, datatype, t.Shape); err != nil {
			return nil, err
		}
		code, bits, err := v2ToDLPack(datatype)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", t.Name, err)
		}
		elements, err := elementCount(t.Name, t.Shape)
		if err != nil {
			return nil, err
		}
		if width := int64(bits / 8); elements*width != int64(len(t.Raw)) {
			return nil, fmt.Errorf("input %q shape %v implies %d bytes of %s but %d were provided",
				t.Name, t.Shape, elements*width, datatype, len(t.Raw))
		}
		if code == dlFloat {
			// as for the JSON form: a model is not given NaN or infinity
			if index, finite := allFinite(t.Raw, bits); !finite {
				return nil, fmt.Errorf("input %q: element %d must be finite", t.Name, index)
			}
		}
		out = append(out, Tensor{Shape: t.Shape, Code: code, Bits: bits, Data: t.Raw})
	}
	return out, nil
}

// allFinite reports whether packed FP32 or FP64 elements are all finite, and
// the index of the first that is not: NaN and the infinities have every bit of
// the exponent set.
func allFinite(raw []byte, bits uint8) (int, bool) {
	if bits == 32 {
		for offset := 0; offset+4 <= len(raw); offset += 4 {
			if binary.LittleEndian.Uint32(raw[offset:])&0x7f800000 == 0x7f800000 {
				return offset / 4, false
			}
		}
		return 0, true
	}
	for offset := 0; offset+8 <= len(raw); offset += 8 {
		if binary.LittleEndian.Uint64(raw[offset:])&0x7ff0000000000000 == 0x7ff0000000000000 {
			return offset / 8, false
		}
	}
	return 0, true
}

// checkSignature compares the datatype and shape of the input at a position
// with what the model declares for it.
func (w *Workload) checkSignature(position int, datatype string, shape []int64) error {
	if position >= len(w.metadata.Inputs) {
		return nil
	}
	spec := w.metadata.Inputs[position]
	if expected := spec.v2Datatype(); datatype != expected {
		return fmt.Errorf("input %q: expected datatype %s, got %s", spec.Name, expected, datatype)
	}
	if spec.Shape != nil {
		if len(shape) != len(spec.Shape) {
			return fmt.Errorf("input %q: expected shape %v, got %v", spec.Name, spec.Shape, shape)
		}
		for dimension, size := range spec.Shape {
			if size >= 0 && size != shape[dimension] {
				return fmt.Errorf("input %q: expected shape %v, got %v", spec.Name, spec.Shape, shape)
			}
		}
	}
	return nil
}

// elementCount multiplies the dimensions of a shape, rejecting negative
// dimensions and overflow (mirrors rust validate_shape).
func elementCount(name string, shape []int64) (int64, error) {
	n := int64(1)
	for _, d := range shape {
		if d < 0 {
			return 0, fmt.Errorf("input %q has a negative dimension in shape %v", name, shape)
		}
		if d != 0 && n > math.MaxInt64/d {
			return 0, fmt.Errorf("input %q shape %v is too large", name, shape)
		}
		n *= d
	}
	return n, nil
}

// inputOrder returns, for each input of the model in turn, the index of the
// tensor given for it: matched by name when every tensor is named after an
// input of the model, positional otherwise.
func inputOrder(names []string, specs []tensorSpec) []int {
	positional := make([]int, len(names))
	for i := range positional {
		positional[i] = i
	}
	if len(specs) == 0 {
		return positional
	}
	byName := make(map[string]int, len(names))
	for i, name := range names {
		if name == "" {
			return positional
		}
		byName[name] = i
	}
	if len(byName) != len(specs) {
		return positional
	}
	ordered := make([]int, len(specs))
	for i, spec := range specs {
		index, found := byName[spec.Name]
		if !found {
			return positional
		}
		ordered[i] = index
	}
	return ordered
}

// Invoke implements core.Workload: the event is an inference request in the
// JSON form of the Open Inference protocol v2, and so is the answer.
func (w *Workload) Invoke(ctx context.Context, event *core.Event) (*core.Response, error) {
	// UseNumber keeps integer precision: plain decoding floats every number, losing
	// bits above 2^53 for INT64.
	dec := json.NewDecoder(bytes.NewReader(event.Body))
	dec.UseNumber()
	var req openinference.RESTInferenceRequest
	if err := dec.Decode(&req); err != nil {
		return nil, &core.InvalidInputError{Err: fmt.Errorf("invalid inference request: %w", err)}
	}

	inputs, err := w.buildInputs(req.Inputs)
	if err != nil {
		return nil, &core.InvalidInputError{Err: err}
	}
	req.Inputs = nil

	outputs, err := w.run(ctx, inputs)
	if err != nil {
		return nil, err
	}
	resp, err := w.buildResponse(req.ID, outputs)
	if err != nil {
		return nil, fmt.Errorf("failed to build response: %w", err)
	}
	body, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal response: %w", err)
	}
	return &core.Response{StatusCode: http.StatusOK, ContentType: "application/json", Body: body}, nil
}

func (w *Workload) buildInputs(in []openinference.RESTInferInputTensor) ([]Tensor, error) {
	// enforce arity up front (else the entry call fails later with an obscure FFI error).
	if w.metadata.Inputs != nil && len(in) != len(w.metadata.Inputs) {
		return nil, fmt.Errorf("expected %d input tensor(s), got %d", len(w.metadata.Inputs), len(in))
	}
	names := make([]string, len(in))
	for i := range in {
		names[i] = in[i].Name
	}
	order := inputOrder(names, w.metadata.Inputs)
	out := make([]Tensor, 0, len(in))
	for position, index := range order {
		t := &in[index]
		datatype := t.Datatype
		if datatype == "" {
			datatype = "FP32" // default when a client omits it
		}
		if err := w.checkSignature(position, datatype, t.Shape); err != nil {
			return nil, err
		}
		code, bits, err := v2ToDLPack(datatype)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", t.Name, err)
		}
		nums, err := collectNumbers(t.Data)
		if err != nil {
			return nil, fmt.Errorf("input %q data: %w", t.Name, err)
		}
		// guard the FFI copy: product(shape) must equal len(nums), else the
		// model reads past the packed buffer and crashes the gateway.
		elements, err := elementCount(t.Name, t.Shape)
		if err != nil {
			return nil, err
		}
		if elements != int64(len(nums)) {
			return nil, fmt.Errorf("input %q shape %v implies %d elements but %d were provided", t.Name, t.Shape, elements, len(nums))
		}
		raw, err := encodeInputBytes(nums, datatype)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", t.Name, err)
		}
		out = append(out, Tensor{Shape: t.Shape, Code: code, Bits: bits, Data: raw})
	}
	return out, nil
}

// buildResponse decodes each output using its actual dtype (from the tensor, not
// the metadata), so a model returning e.g. INT64 indices reports INT64.
func (w *Workload) buildResponse(id string, outs []Tensor) (openinference.RESTInferenceResponse, error) {
	resp := openinference.RESTInferenceResponse{ID: id, Outputs: make([]openinference.RESTInferOutputTensor, len(outs))}
	for i, o := range outs {
		name := w.outputName(i)
		datatype, err := dlpackToV2(int(o.Code), int(o.Bits))
		if err != nil {
			return openinference.RESTInferenceResponse{}, fmt.Errorf("output %q: %w", name, err)
		}
		data, err := decodeOutputData(o.Data, datatype)
		if err != nil {
			return openinference.RESTInferenceResponse{}, fmt.Errorf("output %q: %w", name, err)
		}
		resp.Outputs[i] = openinference.RESTInferOutputTensor{
			Name:     name,
			Shape:    o.Shape,
			Datatype: datatype,
			Data:     data,
		}
	}
	return resp, nil
}
