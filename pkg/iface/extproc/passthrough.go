// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	epb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/relay"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// processMethod is the one call of the external processing service: a
// stream in both directions, for each HTTP request that Envoy handles.
const processMethod = "/envoy.service.ext_proc.v3.ExternalProcessor/Process"

// PassThroughConfiguration holds the attributes of an extproc interface in
// front of a server workload: a process that is an external processor
// already. The gateway relays, and the kind of processor and its options are
// that server's.
type PassThroughConfiguration struct {
	Name string `json:"name"`
	Port int    `json:"port"`
	// GracefulShutdownTimeout, in seconds, bounds the wait for the open
	// streams at a stop when it is shorter than the drain of the gateway.
	GracefulShutdownTimeout int    `json:"gracefulShutdownTimeout,omitempty"`
	MaxConcurrentStreams    uint32 `json:"maxConcurrentStreams,omitempty"`
}

// NewPassThroughConfiguration returns the configuration of an interface in
// front of a server, which decode reads from the configuration file.
func NewPassThroughConfiguration(decode func(target any) error) (*PassThroughConfiguration, error) {
	// what configures the processor of the gateway has no meaning when
	// the gateway is not the processor
	var given map[string]json.RawMessage
	if err := decode(&given); err != nil {
		return nil, fmt.Errorf("invalid extproc interface: %w", err)
	}
	for _, name := range []string{"type", "processingOptions"} {
		if _, has := given[name]; has {
			return nil, fmt.Errorf("invalid extproc interface: %s does not apply in front of a server workload, which is the processor: the gateway relays its streams as they are", name)
		}
	}
	configuration := PassThroughConfiguration{}
	if err := decode(&configuration); err != nil {
		return nil, fmt.Errorf("invalid extproc interface: %w", err)
	}
	if configuration.Port == 0 {
		return nil, errors.New("invalid extproc interface: port is required")
	}
	if configuration.Name == "" {
		configuration.Name = Kind
	}
	return &configuration, nil
}

// PassThroughOptions configure the interface in front of a server.
type PassThroughOptions struct {
	Configuration *PassThroughConfiguration
	Upstream      core.GRPCUpstream
	Pipeline      pipeline.Pipeline
	Logger        *slog.Logger
	// MeterProvider defaults to the global one.
	MeterProvider metric.MeterProvider
}

// PassThrough is the extproc interface in front of a server workload. Every
// call is relayed frame by frame, health and reflection included; of the
// streams of the processor the gateway reads which phase each message is of,
// and nothing else. See docs/design/serverless-gateway.md, section 6.6.3.
type PassThrough struct {
	*relay.GRPC
	grace    time.Duration
	name     string
	messages metric.Int64Counter
}

// NewPassThrough returns an interface that is not listening yet.
func NewPassThrough(opts PassThroughOptions) (*PassThrough, error) {
	if opts.Configuration == nil || opts.Pipeline == nil {
		return nil, errors.New("extproc interface: a configuration and a pipeline are required")
	}
	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}
	configuration := opts.Configuration
	p := &PassThrough{name: configuration.Name, grace: time.Duration(configuration.GracefulShutdownTimeout) * time.Second}
	var err error
	if p.messages, err = opts.MeterProvider.Meter(pipeline.ScopeName).Int64Counter("dh.extproc.messages", metric.WithUnit("{message}"),
		metric.WithDescription("Messages relayed on the streams of an external processor, by direction and phase")); err != nil {
		return nil, err
	}
	p.GRPC, err = relay.NewGRPC(relay.GRPCOptions{
		Kind: Kind, Name: configuration.Name, Address: fmt.Sprintf(":%d", configuration.Port),
		Upstream: opts.Upstream, Pipeline: opts.Pipeline, Describe: p.describe,
		Services:             []*grpc.ServiceDesc{&epb.ExternalProcessor_ServiceDesc},
		MaxConcurrentStreams: configuration.MaxConcurrentStreams, Logger: opts.Logger, MeterProvider: opts.MeterProvider,
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// Shutdown stops accepting streams and lets the open ones finish until ctx
// is done, and no longer than the graceful shutdown timeout when there is
// one; then it closes them.
func (p *PassThrough) Shutdown(ctx context.Context) error {
	if p.grace > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.grace)
		defer cancel()
	}
	return p.GRPC.Shutdown(ctx)
}

// The phases of a stream: what Envoy asks about, and what the processor
// answers. A message is of the phase whose member it carries; the numbers
// are those of the members in ProcessingRequest and ProcessingResponse.
var (
	requestPhases = map[protowire.Number]string{
		2: "request_headers", 3: "response_headers", 4: "request_body", 5: "response_body",
		6: "request_trailers", 7: "response_trailers",
	}
	responsePhases = map[protowire.Number]string{
		1: "request_headers", 2: "response_headers", 3: "request_body", 4: "response_body",
		5: "request_trailers", 6: "response_trailers", 7: "immediate_response", 11: "immediate_response",
	}
	phaseNames = []string{
		"request_headers", "request_body", "request_trailers", "response_headers", "response_body", "response_trailers",
		"immediate_response",
	}
)

// phaseOf reads which phase a message is of: the first member that names
// one. The members are passed over by their lengths: the headers and the
// bodies of the request that Envoy handles are not read.
func phaseOf(head []byte, phases map[protowire.Number]string) string {
	for len(head) > 0 {
		number, kind, tagSize := protowire.ConsumeTag(head)
		if tagSize < 0 {
			return ""
		}
		if name, is := phases[number]; is && kind == protowire.BytesType {
			return name
		}
		// a member before it, such as a flag: passed over
		size := protowire.ConsumeFieldValue(number, kind, head[tagSize:])
		if size < 0 {
			return ""
		}
		head = head[tagSize+size:]
	}
	return ""
}

// stream counts the messages of one stream of the processor.
type stream struct {
	interfaceName      string
	messages           metric.Int64Counter
	received, sent     atomic.Int64
	asked, immediately map[string]*atomic.Int64
}

func (p *PassThrough) describe(method string) relay.GRPCCall {
	if method != processMethod {
		return relay.GRPCCall{} // health, reflection: relayed like any call
	}
	counted := &stream{interfaceName: p.name, messages: p.messages, asked: map[string]*atomic.Int64{}, immediately: map[string]*atomic.Int64{}}
	for _, name := range phaseNames {
		counted.asked[name], counted.immediately[name] = &atomic.Int64{}, &atomic.Int64{}
	}
	return relay.GRPCCall{Each: counted.each, Done: counted.attributes}
}

func (s *stream) each(fromClient bool, head []byte, whole func() []byte) {
	direction, phases, total, counts := "sent", responsePhases, &s.sent, s.immediately
	if fromClient {
		direction, phases, total, counts = "received", requestPhases, &s.received, s.asked
	}
	total.Add(1)
	// The member that names the phase is at the start of nearly every
	// message, Envoy's among them. Only when it is not found there is the
	// message put together to look further: after a member of any size,
	// which is passed over by its length.
	phase := phaseOf(head, phases)
	if phase == "" && len(head) >= relay.HeadBytes {
		phase = phaseOf(whole(), phases)
	}
	if count := counts[phase]; count != nil {
		count.Add(1)
	}
	if phase == "" {
		phase = "other"
	}
	s.messages.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("dh.interface", Kind), attribute.String("dh.interface.name", s.interfaceName),
		attribute.String("direction", direction), attribute.String("dh.extproc.phase", phase)))
}

// attributes are those of the span of the stream: how many messages went
// each way, which phases Envoy asked about, and whether the processor
// answered the request itself.
func (s *stream) attributes() []attribute.KeyValue {
	attributes := []attribute.KeyValue{
		attribute.Int64("dh.extproc.messages.received", s.received.Load()),
		attribute.Int64("dh.extproc.messages.sent", s.sent.Load()),
	}
	for _, name := range phaseNames {
		if count := s.asked[name].Load(); count > 0 {
			attributes = append(attributes, attribute.Int64("dh.extproc.phase."+name, count))
		}
	}
	if s.immediately["immediate_response"].Load() > 0 {
		attributes = append(attributes, attribute.Bool("dh.extproc.immediate_response", true))
	}
	return attributes
}
