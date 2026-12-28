// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package core defines what the gateway's interfaces and workloads exchange:
// events, responses, the Workload contract and its optional capabilities.
// It is the frozen contract of docs/design/serverless-gateway.md, section
// 6.4, and depends on nothing else in this repository.
package core

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"google.golang.org/grpc"
)

// Event is one discrete input for a workload: an HTTP request, a media frame,
// an ext_proc phase, a WebSocket message.
type Event struct {
	// ID identifies the event in logs, traces and worker frames.
	ID string
	// Interface is the kind of the interface that produced the event ("http",
	// "rtsp", ...) and Name the name of that interface in the configuration.
	Interface string
	Name      string

	Method string
	Path   string
	URL    string
	// Headers holds one value per name; repeated headers are joined with ", ".
	Headers map[string]string
	// Fields carries the query parameters of an HTTP request and the
	// interface-specific attributes of other events (frame_num, ...).
	Fields      map[string]any
	ContentType string
	// Body is nil when the input had no body at all, which a workload may
	// present differently from an empty body.
	//
	// The bytes must not change, nor be given to anything else, after the
	// event was handed to a workload: not even when Invoke has returned.
	// A call that ends while its event is on the way to a worker returns
	// at once, and what is left of the body is written after it. An
	// interface that took its bodies from a pool would send a worker the
	// bytes of another event, without an error anywhere.
	Body      []byte
	Timestamp time.Time
}

// Response is the answer of a workload to an event.
type Response struct {
	StatusCode  int
	ContentType string
	Headers     map[string]string
	Body        []byte
	// Stream is non-nil for a streamed response: Body is then empty and the
	// chunks arrive on the channel, which the workload closes at the end.
	Stream <-chan []byte
	// StreamErr, when not nil, tells after Stream is closed whether the
	// stream ended early: the rest of the response is missing.
	StreamErr func() error
	// StreamCut, when not nil, is closed when the workload ends the stream
	// itself before its end, as for a reader that is too far behind. Who
	// is writing a chunk to that reader need not wait for it to be taken:
	// Stream is closed soon after, and StreamErr says why.
	StreamCut <-chan struct{}
}

// Workload is what every workload implements.
type Workload interface {
	// Invoke is the event path: one event in, one response out. A workload
	// without an event path returns ErrUnsupported. An error is a failure of
	// the gateway or of the transport to the workload; a failure of the user
	// code is a Response with an error status.
	Invoke(ctx context.Context, ev *Event) (*Response, error)
	// Ready returns nil when the workload can answer.
	Ready(ctx context.Context) error
	// Close stops the workload, waiting for it until ctx is done.
	Close(ctx context.Context) error
}

// The interfaces below are optional capabilities. An interface asks a workload
// for the capability it needs with a type assertion and, where it has an event
// path, falls back to Invoke.

// HTTPUpstream is a workload that serves HTTP. Used for pass-through by the
// http, openai, openinference (REST) and websocket interfaces.
type HTTPUpstream interface {
	Transport() http.RoundTripper
	BaseURL() *url.URL
}

// GRPCUpstream is a workload that serves gRPC. Used for pass-through by the
// openinference (gRPC) and extproc interfaces.
type GRPCUpstream interface {
	Conn() *grpc.ClientConn
}

// TensorInvoker is a workload that takes typed tensors, without the JSON form
// of the Open Inference protocol. Implemented by the in-process TVM workload.
type TensorInvoker interface {
	Infer(ctx context.Context, req *InferRequest) (*InferResponse, error)
}

// TensorMetadataProvider is a workload that knows the tensors of its model.
type TensorMetadataProvider interface {
	ModelTensors() (inputs, outputs []TensorDef)
}

// Runner is a workload that runs to completion. Used by the job interface;
// implemented by the python and command workloads.
type Runner interface {
	// Run starts the workload and waits for it. exitCode is the result of the
	// run (section 4.4 of the design); err is a failure to run it at all.
	Run(ctx context.Context) (exitCode int, err error)
}

// TensorDef describes a tensor of a model, with the names of the Open
// Inference protocol.
type TensorDef struct {
	Name     string
	Datatype string
	Shape    []int64
	// Affine quantization parameters, present only for quantized models.
	Scale              []float64
	ZeroPoint          []int64
	QuantizedDimension int64
}

// Tensor is a tensor with its contents.
type Tensor struct {
	Name     string
	Datatype string
	Shape    []int64
	// Raw holds the elements in little-endian byte order, as
	// raw_input_contents does in the Open Inference gRPC protocol. It may
	// alias the buffer of the request: do not keep it after the call.
	Raw []byte
}

// InferRequest is a typed inference request.
type InferRequest struct {
	ID           string
	ModelName    string
	ModelVersion string
	Inputs       []Tensor
	// Outputs names the requested outputs; empty means all.
	Outputs []string
}

// InferResponse is a typed inference response.
type InferResponse struct {
	ID           string
	ModelName    string
	ModelVersion string
	Outputs      []Tensor
}
