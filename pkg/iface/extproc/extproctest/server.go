// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package extproctest is an external processor of Envoy for tests: the kind
// of server the extproc interface is put in front of. It is written against
// the service definition alone, and shares nothing with the processor the
// gateway runs for a function.
package extproctest

import (
	"io"
	"net"
	"sync/atomic"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	epb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
)

// Processor adds a header to what passes, and refuses requests for /deny.
type Processor struct {
	epb.UnimplementedExternalProcessorServer
	// Streams is the number of streams it has served, and Metadata what the
	// last one came with.
	Streams  atomic.Int64
	Metadata atomic.Value
}

func set(name, value string) *epb.HeaderMutation {
	return &epb.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{
		{Header: &corev3.HeaderValue{Key: name, RawValue: []byte(value)}},
	}}
}

// Process implements the service: one answer for each message of Envoy.
func (p *Processor) Process(stream epb.ExternalProcessor_ProcessServer) error {
	p.Streams.Add(1)
	if incoming, has := metadata.FromIncomingContext(stream.Context()); has {
		p.Metadata.Store(incoming)
	}
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		answer := &epb.ProcessingResponse{}
		switch asked := request.Request.(type) {
		case *epb.ProcessingRequest_RequestHeaders:
			for _, header := range asked.RequestHeaders.GetHeaders().GetHeaders() {
				if header.Key == ":path" && string(header.RawValue) == "/deny" {
					answer.Response = &epb.ProcessingResponse_ImmediateResponse{ImmediateResponse: &epb.ImmediateResponse{
						Status: &typev3.HttpStatus{Code: typev3.StatusCode_Forbidden}, Body: []byte("denied by the processor"),
					}}
				}
			}
			if answer.Response == nil {
				answer.Response = &epb.ProcessingResponse_RequestHeaders{RequestHeaders: &epb.HeadersResponse{
					Response: &epb.CommonResponse{HeaderMutation: set("x-processed", "request")},
				}}
			}
		case *epb.ProcessingRequest_RequestBody:
			answer.Response = &epb.ProcessingResponse_RequestBody{RequestBody: &epb.BodyResponse{}}
		case *epb.ProcessingRequest_RequestTrailers:
			answer.Response = &epb.ProcessingResponse_RequestTrailers{RequestTrailers: &epb.TrailersResponse{}}
		case *epb.ProcessingRequest_ResponseHeaders:
			answer.Response = &epb.ProcessingResponse_ResponseHeaders{ResponseHeaders: &epb.HeadersResponse{
				Response: &epb.CommonResponse{HeaderMutation: set("x-processed", "response")},
			}}
		case *epb.ProcessingRequest_ResponseBody:
			answer.Response = &epb.ProcessingResponse_ResponseBody{ResponseBody: &epb.BodyResponse{}}
		case *epb.ProcessingRequest_ResponseTrailers:
			answer.Response = &epb.ProcessingResponse_ResponseTrailers{ResponseTrailers: &epb.TrailersResponse{}}
		}
		if err := stream.Send(answer); err != nil {
			return err
		}
	}
}

// Serve serves the processor, with the health service of gRPC, on the
// listener, and returns it with its server, which the caller stops.
func Serve(listener net.Listener) (*Processor, *grpc.Server) {
	processor := &Processor{}
	server := grpc.NewServer()
	epb.RegisterExternalProcessorServer(server, processor)
	healthpb.RegisterHealthServer(server, health.NewServer())
	go server.Serve(listener) // nolint: errcheck
	return processor, server
}
