// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package obs

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Telemetry is the OpenTelemetry setup of the gateway.
type Telemetry struct {
	// MetricsHandler serves the Prometheus scrape endpoint; nil when it is
	// not enabled.
	MetricsHandler http.Handler
	// Traces reports whether spans are exported.
	Traces bool

	shutdown []func(context.Context) error
}

// TelemetryOptions select what is set up.
type TelemetryOptions struct {
	// ServiceName is the default of service.name, which OTEL_SERVICE_NAME
	// overrides.
	ServiceName string
	// Prometheus enables the scrape endpoint.
	Prometheus bool
}

// SetupTelemetry configures OpenTelemetry from the standard OTEL_*
// environment variables and installs the global providers. Traces and metrics
// are exported with OTLP when an endpoint is configured; without one, and
// without Prometheus, nothing is installed and telemetry costs nothing.
func SetupTelemetry(ctx context.Context, opts TelemetryOptions) (*Telemetry, error) {
	telemetry := &Telemetry{}
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") {
		return telemetry, nil
	}
	tracesTo := endpointFor("TRACES")
	metricsTo := endpointFor("METRICS")
	if !tracesTo && !metricsTo && !opts.Prometheus {
		return telemetry, nil
	}

	attributes := []attribute.KeyValue{}
	if os.Getenv("OTEL_SERVICE_NAME") == "" {
		name := opts.ServiceName
		if name == "" {
			name = "dhgateway"
		}
		attributes = append(attributes, attribute.String("service.name", name))
	}
	if project := os.Getenv("PROJECT_NAME"); project != "" {
		attributes = append(attributes, attribute.String("dh.project", project))
	}
	if run := os.Getenv("RUN_ID"); run != "" {
		attributes = append(attributes, attribute.String("dh.run.id", run))
	}
	described, err := resource.New(ctx, resource.WithAttributes(attributes...), resource.WithFromEnv(), resource.WithTelemetrySDK())
	if err != nil {
		return nil, err
	}

	if tracesTo {
		var exporter sdktrace.SpanExporter
		if protocolFor("TRACES") == "grpc" {
			exporter, err = otlptracegrpc.New(ctx)
		} else {
			exporter, err = otlptracehttp.New(ctx)
		}
		if err != nil {
			return nil, err
		}
		provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(described))
		otel.SetTracerProvider(provider)
		telemetry.shutdown = append(telemetry.shutdown, provider.Shutdown)
		telemetry.Traces = true
	}

	var readers []sdkmetric.Option
	if metricsTo {
		var exporter sdkmetric.Exporter
		if protocolFor("METRICS") == "grpc" {
			exporter, err = otlpmetricgrpc.New(ctx)
		} else {
			exporter, err = otlpmetrichttp.New(ctx)
		}
		if err != nil {
			return nil, err
		}
		readers = append(readers, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)))
	}
	if opts.Prometheus {
		registry := prometheus.NewRegistry()
		exporter, err := otelprometheus.New(otelprometheus.WithRegisterer(registry))
		if err != nil {
			return nil, err
		}
		readers = append(readers, sdkmetric.WithReader(exporter))
		telemetry.MetricsHandler = promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	}
	if len(readers) > 0 {
		provider := sdkmetric.NewMeterProvider(append(readers, sdkmetric.WithResource(described))...)
		otel.SetMeterProvider(provider)
		telemetry.shutdown = append(telemetry.shutdown, provider.Shutdown)
	}
	return telemetry, nil
}

// endpointFor reports whether an OTLP endpoint is configured for a signal.
func endpointFor(signal string) bool {
	if exporter := os.Getenv("OTEL_" + signal + "_EXPORTER"); exporter == "none" {
		return false
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_"+signal+"_ENDPOINT") != ""
}

// protocolFor returns the OTLP protocol of a signal: "grpc", or
// "http/protobuf", which is the default.
func protocolFor(signal string) string {
	if protocol := os.Getenv("OTEL_EXPORTER_OTLP_" + signal + "_PROTOCOL"); protocol != "" {
		return protocol
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
}

// Shutdown flushes what is buffered and stops the exporters, within timeout.
func (t *Telemetry) Shutdown(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var failures []error
	for _, shutdown := range t.shutdown {
		failures = append(failures, shutdown(ctx))
	}
	return errors.Join(failures...)
}
