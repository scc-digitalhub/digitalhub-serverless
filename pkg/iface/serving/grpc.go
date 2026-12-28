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
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline"
)

// otherMethod names, in the metrics, a method that no server knows: clients
// may ask for any name, and each would be a time series of its own.
const otherMethod = "_OTHER"

// GRPCMetrics returns the options of a gRPC server that records
// rpc.server.duration, in milliseconds as the conventions have it, for every
// call it handles: one that is relayed, and a stream, when it is over. A nil
// provider is the global one.
func GRPCMetrics(provider metric.MeterProvider) ([]grpc.ServerOption, error) {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	duration, err := provider.Meter(pipeline.ScopeName).Float64Histogram("rpc.server.duration", metric.WithUnit("ms"),
		metric.WithDescription("Duration of the gRPC calls served"))
	if err != nil {
		return nil, err
	}
	record := func(ctx context.Context, fullMethod string, begin time.Time, err error) {
		result, is := status.FromError(err)
		if !is {
			result = status.FromContextError(err) // as the server answers it
		}
		service, method, _ := strings.Cut(strings.TrimPrefix(fullMethod, "/"), "/")
		if result.Code() == codes.Unimplemented {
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
