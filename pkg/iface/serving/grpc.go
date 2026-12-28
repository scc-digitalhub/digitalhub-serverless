// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package serving

import (
	"context"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	reflectionalphapb "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// otherMethod names, in the metrics, a method that is not one of the services
// of the interface: clients may ask for any name, and each would be a time
// series of its own.
const otherMethod = "_OTHER"

// GRPCMetrics returns the options of a gRPC server that records
// rpc.server.duration, in milliseconds as the conventions have it, for every
// call it handles: one that is relayed, and a stream, when it is over. A nil
// provider is the global one.
//
// services are those of the protocol of the interface; health and reflection
// are known without being named. A method of any other is recorded under one
// name for all, whatever becomes of the call. For that the options have a
// handler of unknown methods, which answers as gRPC does without one: gRPC
// runs no interceptor for a call it refuses itself. A server that handles
// them, as a relay does, sets its own after these options.
func GRPCMetrics(provider metric.MeterProvider, services ...*grpc.ServiceDesc) ([]grpc.ServerOption, error) {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	duration, err := provider.Meter(pipeline.ScopeName).Float64Histogram("rpc.server.duration", metric.WithUnit("ms"),
		metric.WithDescription("Duration of the gRPC calls served"))
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, service := range append(services, &healthpb.Health_ServiceDesc,
		&reflectionpb.ServerReflection_ServiceDesc, &reflectionalphapb.ServerReflection_ServiceDesc) {
		for _, method := range service.Methods {
			known["/"+service.ServiceName+"/"+method.MethodName] = true
		}
		for _, stream := range service.Streams {
			known["/"+service.ServiceName+"/"+stream.StreamName] = true
		}
	}
	record := func(ctx context.Context, fullMethod string, begin time.Time, err error) {
		result, is := status.FromError(err)
		if !is {
			result = status.FromContextError(err) // as the server answers it
		}
		service, method, _ := strings.Cut(strings.TrimPrefix(fullMethod, "/"), "/")
		if !known[fullMethod] {
			service, method = otherMethod, otherMethod
		}
		duration.Record(context.WithoutCancel(ctx), float64(time.Since(begin))/float64(time.Millisecond), metric.WithAttributes(
			attribute.String("rpc.system", "grpc"),
			attribute.String("rpc.service", service),
			attribute.String("rpc.method", method),
			attribute.Int("rpc.grpc.status_code", int(result.Code())),
		))
	}
	return []grpc.ServerOption{
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			method, _ := grpc.MethodFromServerStream(stream)
			return status.Errorf(codes.Unimplemented, "unknown method %s", method)
		}),
		grpc.ChainUnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			begin := time.Now()
			response, err := handler(ctx, request)
			record(ctx, info.FullMethod, begin, err)
			return response, err
		}),
		grpc.ChainStreamInterceptor(func(server any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			begin := time.Now()
			err := handler(server, stream)
			record(stream.Context(), info.FullMethod, begin, err)
			return err
		}),
	}, nil
}
