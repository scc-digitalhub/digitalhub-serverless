// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openinference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// maxCheckedBody bounds a request that is read to be validated: the same
// 512 MiB the event path accepts.
const maxCheckedBody = 512 << 20

// PassThrough is the openinference interface in front of a server workload:
// a model server that already speaks the protocol. Nothing is converted.
// REST requests are relayed as HTTP and gRPC calls frame by frame, to the
// workload's own REST and gRPC ports; the gateway reads the name of the
// model, for its telemetry, and answers no route itself. With translate the
// gRPC port is served in front of a workload that has the REST API only.
// See docs/design/serverless-gateway.md, section 6.6.3.
type PassThrough struct {
	configuration *Configuration
	logger        *slog.Logger

	rest         *relay.HTTP
	grpc         *relay.GRPC
	translated   *grpc.Server
	grpcListener net.Listener
	serving      sync.WaitGroup
}

// PassThroughOptions configure the interface in front of a server.
type PassThroughOptions struct {
	Configuration *Configuration
	// HTTP and GRPC are the upstreams of the workload, as the other
	// interfaces that relay are given them. Either is nil when the workload
	// does not serve it; what the interface is asked to expose must be
	// there.
	HTTP     core.HTTPUpstream
	GRPC     core.GRPCUpstream
	Pipeline pipeline.Pipeline
	Logger   *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// NewPassThrough returns an interface that is not listening yet.
func NewPassThrough(opts PassThroughOptions) (*PassThrough, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, fmt.Errorf("openinference interface: a configuration and a pipeline are required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	configuration := opts.Configuration
	p := &PassThrough{configuration: configuration, logger: opts.Logger}
	httpUpstream, grpcUpstream := opts.HTTP, opts.GRPC
	servesHTTP := httpUpstream != nil && httpUpstream.BaseURL() != nil
	servesGRPC := grpcUpstream != nil && grpcUpstream.Conn() != nil

	if configuration.EnableREST {
		if !servesHTTP {
			return nil, errors.New("invalid openinference interface: the REST port is relayed to the workload, which has no workload.http: set it, or set enable_rest to false")
		}
		var err error
		p.rest, err = relay.NewHTTP(relay.HTTPOptions{
			Kind: Kind, Name: configuration.Name, Address: fmt.Sprintf(":%d", configuration.RESTPort),
			Upstream: httpUpstream, Pipeline: opts.Pipeline,
			Describe: p.describeREST, WriteError: writeGatewayError, Logger: opts.Logger, MeterProvider: opts.MeterProvider,
		})
		if err != nil {
			return nil, err
		}
	}
	switch {
	case !configuration.EnableGRPC:
	case configuration.Translate:
		if !servesHTTP {
			return nil, errors.New("invalid openinference interface: translate turns gRPC calls into REST requests to the workload, which has no workload.http")
		}
		var err error
		if p.translated, err = newTranslator(configuration, httpUpstream, opts.Pipeline, opts.MeterProvider, opts.Logger); err != nil {
			return nil, err
		}
	default:
		if !servesGRPC {
			return nil, errors.New("invalid openinference interface: the gRPC port is relayed to the workload, which has no workload.grpc: set it, set enable_grpc to false, or set translate to true to serve gRPC in front of the REST API of the workload")
		}
		var err error
		p.grpc, err = relay.NewGRPC(relay.GRPCOptions{
			Kind: Kind, Name: configuration.Name, Address: fmt.Sprintf(":%d", configuration.GRPCPort),
			Upstream: grpcUpstream, Pipeline: opts.Pipeline, Describe: p.describeGRPC,
			Services: []*grpc.ServiceDesc{&pb.GRPCInferenceService_ServiceDesc}, Logger: opts.Logger, MeterProvider: opts.MeterProvider,
		})
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Start opens the ports and serves in the background.
func (p *PassThrough) Start() error {
	if p.rest != nil {
		if err := p.rest.Start(); err != nil {
			return err
		}
	}
	stopREST := func() {
		if p.rest != nil {
			p.rest.Shutdown(context.Background()) // nolint: errcheck
		}
	}
	if p.grpc != nil {
		if err := p.grpc.Start(); err != nil {
			stopREST()
			return err
		}
	}
	if p.translated != nil {
		listener, err := net.Listen("tcp", fmt.Sprintf(":%d", p.configuration.GRPCPort))
		if err != nil {
			stopREST()
			return fmt.Errorf("openinference interface %q: gRPC: %w", p.configuration.Name, err)
		}
		p.grpcListener = listener
		p.serving.Add(1)
		go func() {
			defer p.serving.Done()
			if err := p.translated.Serve(listener); err != nil && err != grpc.ErrServerStopped {
				p.logger.Error("gRPC server failed", "error", err)
			}
		}()
	}
	return nil
}

// RESTAddr and GRPCAddr are the addresses the interface listens on, once
// started; empty for a protocol that is not enabled.
func (p *PassThrough) RESTAddr() string {
	if p.rest == nil {
		return ""
	}
	return p.rest.Addr()
}

func (p *PassThrough) GRPCAddr() string {
	switch {
	case p.grpc != nil:
		return p.grpc.Addr()
	case p.grpcListener != nil:
		return p.grpcListener.Addr().String()
	}
	return ""
}

// Shutdown stops accepting requests and lets those in flight finish until ctx
// is done; then it closes what is left.
func (p *PassThrough) Shutdown(ctx context.Context) error {
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultShutdownTimeout)
		defer cancel()
	}
	var stopping sync.WaitGroup
	if p.rest != nil {
		stopping.Go(func() { p.rest.Shutdown(ctx) }) // nolint: errcheck
	}
	if p.grpc != nil {
		stopping.Go(func() { p.grpc.Shutdown(ctx) }) // nolint: errcheck
	}
	if p.translated != nil {
		stopping.Go(func() {
			stopped := make(chan struct{})
			go func() {
				p.translated.GracefulStop()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-ctx.Done():
				p.logger.Warn("gRPC server did not shut down in time, closing its connections")
				go p.translated.Stop()
			}
		})
	}
	stopping.Wait()
	return nil
}

// writeGatewayError answers a REST request the gateway itself fails, with
// the error body of the protocol.
func writeGatewayError(w http.ResponseWriter, statusCode int, reason, _ string) {
	message := gatewayMessages[reason]
	if message == "" {
		message = "Failed to process request"
	}
	body, _ := json.Marshal(ErrorResponse{Error: message})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	w.Write(body) // nolint: errcheck
}

// route reads the path of a REST request: the template of its route, which
// names the call, and the model it is about. An unknown path has no
// template: its call is named by the method alone.
func route(path string) (template, model, version string) {
	// The path as it was written is cut at its slashes, and each segment is
	// then read as the server reads it. So a name with an escaped slash is
	// one name, and a word of the protocol with an escaped letter is that
	// word: "%69nfer" is an inference here as it is there.
	parts := strings.Split(strings.TrimSuffix(path, "/"), "/")
	for index, segment := range parts {
		if unescaped, err := url.PathUnescape(segment); err == nil {
			parts[index] = unescaped
		}
	}
	if len(parts) < 2 || parts[0] != "" || parts[1] != "v2" {
		return "", "", ""
	}
	parts = parts[2:]
	switch {
	case len(parts) == 0:
		return "/v2", "", ""
	case len(parts) == 2 && parts[0] == "health" && (parts[1] == "live" || parts[1] == "ready"):
		return "/v2/health/" + parts[1], "", ""
	case len(parts) < 2 || parts[0] != "models":
		return "", "", ""
	}
	model = parts[1]
	template = "/v2/models/{model}"
	parts = parts[2:]
	if len(parts) >= 2 && parts[0] == "versions" {
		version = parts[1]
		template += "/versions/{version}"
		parts = parts[2:]
	}
	switch {
	case len(parts) == 0:
	case len(parts) == 1 && (parts[0] == "infer" || parts[0] == "ready"):
		template += "/" + parts[0]
	default:
		// an extension of a server, such as generate or a repository route:
		// its path is not known to have few values
		return "", model, version
	}
	return template, model, version
}

func modelAttributes(model, version string) []attribute.KeyValue {
	var attributes []attribute.KeyValue
	if model != "" {
		attributes = append(attributes, attribute.String("dh.model.name", model))
	}
	if version != "" {
		attributes = append(attributes, attribute.String("dh.model.version", version))
	}
	return attributes
}

// describeREST says what the gateway knows of a REST request.
func (p *PassThrough) describeREST(request *http.Request) relay.Exchange {
	template, model, version := route(request.URL.EscapedPath())
	exchange := relay.Exchange{Route: template, Attributes: modelAttributes(model, version)}
	if p.configuration.Validate && request.Method == http.MethodPost && strings.HasSuffix(template, "/infer") {
		exchange.Before = checkREST
	}
	return exchange
}

// sharedMemory is the parameter of a tensor whose data are in a region of
// memory that client and server share (an extension of Triton): the request
// carries none of them.
const sharedMemory = "shared_memory_region"

// checkREST validates the tensors of an inference request, as the event
// path does, and puts the body back for the relay. What it cannot read is
// left to the workload, unchecked: a request with tensors as binary data
// after the JSON, a compressed one, and a tensor whose data are in shared
// memory.
func checkREST(request *http.Request) *relay.Refusal {
	if request.Header.Get(binaryHeader) != "" {
		return nil
	}
	if encoding := request.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return nil
	}
	refuse := func(statusCode int, message string) *relay.Refusal {
		body, _ := json.Marshal(ErrorResponse{Error: message})
		return &relay.Refusal{Status: statusCode, ContentType: "application/json", Body: body}
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, maxCheckedBody+1))
	if err != nil {
		return refuse(http.StatusBadRequest, "Failed to read request")
	}
	if len(body) > maxCheckedBody {
		return refuse(http.StatusRequestEntityTooLarge, "Request body too large (max 512MB)")
	}
	request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	var inferRequest RESTInferenceRequest
	if err := decodeJSON(body, &inferRequest); err != nil {
		return refuse(http.StatusBadRequest, "Invalid request format")
	}
	for index := range inferRequest.Inputs {
		input := &inferRequest.Inputs[index]
		if _, shared := input.Parameters[sharedMemory]; shared {
			continue
		}
		if err := checkInputTensor(input); err != nil {
			return refuse(http.StatusBadRequest, fmt.Sprintf("input[%d] %q: %v", index, input.Name, err))
		}
	}
	return nil
}

// The methods of the inference service whose request begins with the name
// and the version of a model.
var modelMethods = map[string]bool{
	pb.GRPCInferenceService_ModelInfer_FullMethodName:    true,
	pb.GRPCInferenceService_ModelReady_FullMethodName:    true,
	pb.GRPCInferenceService_ModelMetadata_FullMethodName: true,
}

// describeGRPC says what the gateway reads of a gRPC call.
func (p *PassThrough) describeGRPC(method string) relay.GRPCCall {
	if !modelMethods[method] {
		return relay.GRPCCall{}
	}
	infer := method == pb.GRPCInferenceService_ModelInfer_FullMethodName
	// what the gateway reads of every such call, from the start of its message
	read := func(message []byte) []attribute.KeyValue {
		fields := leadingStrings(message, 3)
		attributes := modelAttributes(fields[0], fields[1])
		// the third field is the id of an inference, and of nothing else
		if infer && fields[2] != "" {
			attributes = append(attributes, attribute.String("dh.request.id", fields[2]))
		}
		return attributes
	}
	if p.configuration.Validate && infer {
		// The message is decoded to be checked, which takes several times
		// its size in memory: it has the limit of a request over REST.
		return relay.GRPCCall{Whole: true, Limit: maxCheckedBody, First: func(message []byte) ([]attribute.KeyValue, error) {
			attributes := read(message)
			request := &pb.ModelInferRequest{}
			if err := proto.Unmarshal(message, request); err != nil {
				return attributes, status.Error(codes.InvalidArgument, "the request is not a ModelInferRequest")
			}
			converter := &grpcInferenceServer{trigger: &openInference{configuration: p.configuration, logger: p.logger}}
			checked, places := withoutSharedMemory(request)
			if _, err := converter.convertGRPCToRESTRequest(checked); err != nil {
				// an input is named by its place in the request of the
				// client, not among those that are checked
				var input *inputError
				if errors.As(err, &input) && input.index < len(places) {
					input.index = places[input.index]
				}
				return attributes, status.Error(codes.InvalidArgument, err.Error())
			}
			return attributes, nil
		}}
	}
	return relay.GRPCCall{First: func(message []byte) ([]attribute.KeyValue, error) { return read(message), nil }}
}

// withoutSharedMemory returns the request with the inputs that can be
// checked: not those whose data are in shared memory, which carry none. The
// raw contents of a request are those of its other inputs, in their order.
// places are where the inputs that are left were in the request; nil when
// none was taken out.
func withoutSharedMemory(request *pb.ModelInferRequest) (checked *pb.ModelInferRequest, places []int) {
	shared := false
	for _, input := range request.GetInputs() {
		if _, is := input.GetParameters()[sharedMemory]; is {
			shared = true
		}
	}
	if !shared {
		return request, nil
	}
	checked = &pb.ModelInferRequest{
		ModelName: request.GetModelName(), ModelVersion: request.GetModelVersion(), Id: request.GetId(),
		Parameters: request.GetParameters(), Outputs: request.GetOutputs(), RawInputContents: request.GetRawInputContents(),
	}
	for place, input := range request.GetInputs() {
		if _, is := input.GetParameters()[sharedMemory]; !is {
			checked.Inputs = append(checked.Inputs, input)
			places = append(places, place)
		}
	}
	return checked, places
}

// leadingStrings reads the string fields numbered 1 to count at the start
// of a protocol buffers message, of which it may be shown only the
// beginning. The requests of the inference service begin with the name and
// the version of the model, and the tensors come after: they are not
// touched. A field that is absent, out of order after a later one, or cut by
// the end of what is shown, is left empty.
func leadingStrings(message []byte, count int) []string {
	fields := make([]string, count)
	for len(message) > 0 {
		number, kind, tagSize := protowire.ConsumeTag(message)
		if tagSize < 0 || int(number) > count || kind != protowire.BytesType {
			break
		}
		value, size := protowire.ConsumeBytes(message[tagSize:])
		if size < 0 {
			break
		}
		fields[number-1] = string(value)
		message = message[tagSize+size:]
	}
	return fields
}
