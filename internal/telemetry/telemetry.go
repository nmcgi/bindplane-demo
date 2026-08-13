// Package telemetry wires up the OpenTelemetry SDK for all three signals
// (logs, metrics, traces) and exports them over OTLP/gRPC to a collector.
//
// In this demo the collector is a Bindplane-managed BDOT collector, so
// everything that leaves this process can be shaped, filtered, masked and
// routed from the Bindplane UI without touching application code.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

// Config describes how the SDK connects to the collector. Everything is
// overridable by environment variable so the same binary works on a laptop,
// in Docker Compose, or in Kubernetes.
type Config struct {
	ServiceName    string
	ServiceVersion string
	Environment    string
	// Endpoint is host:port of the collector's OTLP gRPC receiver.
	Endpoint string
	Insecure bool
}

// ConfigFromEnv reads the standard OTEL_* environment variables where they
// exist and falls back to demo-friendly defaults.
func ConfigFromEnv() Config {
	return Config{
		ServiceName:    env("OTEL_SERVICE_NAME", "checkout-service"),
		ServiceVersion: env("SERVICE_VERSION", "1.4.2"),
		Environment:    env("DEPLOYMENT_ENV", "demo"),
		Endpoint:       env("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4317"),
		Insecure:       env("OTEL_EXPORTER_OTLP_INSECURE", "true") == "true",
	}
}

// Providers holds the configured SDK providers plus a single Shutdown that
// flushes all of them.
type Providers struct {
	Logger   *sdklog.LoggerProvider
	Meter    *sdkmetric.MeterProvider
	Tracer   *sdktrace.TracerProvider
	Resource *resource.Resource

	shutdowns []func(context.Context) error
}

// Shutdown flushes and stops every provider. Call it before exiting so the
// last batch of telemetry actually reaches the collector.
func (p *Providers) Shutdown(ctx context.Context) error {
	var errs []error
	for i := len(p.shutdowns) - 1; i >= 0; i-- {
		if err := p.shutdowns[i](ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Setup builds the resource and all three signal pipelines.
func Setup(ctx context.Context, cfg Config) (*Providers, error) {
	host, _ := os.Hostname()

	res, err := resource.Merge(resource.Default(), resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(cfg.ServiceName),
		semconv.ServiceVersion(cfg.ServiceVersion),
		semconv.ServiceNamespace("storefront"),
		semconv.DeploymentEnvironmentName(cfg.Environment),
		semconv.HostName(host),
	))
	if err != nil {
		return nil, fmt.Errorf("build resource: %w", err)
	}

	p := &Providers{Resource: res}

	// ---- Traces ----------------------------------------------------------
	traceOpts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(cfg.Endpoint)}
	if cfg.Insecure {
		traceOpts = append(traceOpts, otlptracegrpc.WithInsecure())
	}
	traceExp, err := otlptracegrpc.New(ctx, traceOpts...)
	if err != nil {
		return nil, fmt.Errorf("trace exporter: %w", err)
	}
	p.Tracer = sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(traceExp, sdktrace.WithBatchTimeout(2*time.Second)),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	p.shutdowns = append(p.shutdowns, p.Tracer.Shutdown)
	otel.SetTracerProvider(p.Tracer)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	// ---- Metrics ---------------------------------------------------------
	metricOpts := []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpoint(cfg.Endpoint)}
	if cfg.Insecure {
		metricOpts = append(metricOpts, otlpmetricgrpc.WithInsecure())
	}
	metricExp, err := otlpmetricgrpc.New(ctx, metricOpts...)
	if err != nil {
		return nil, fmt.Errorf("metric exporter: %w", err)
	}
	p.Meter = sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp,
			sdkmetric.WithInterval(10*time.Second))),
	)
	p.shutdowns = append(p.shutdowns, p.Meter.Shutdown)
	otel.SetMeterProvider(p.Meter)

	// Go runtime metrics come for free and give Bindplane something to graph
	// besides the app's own instruments.
	if err := runtime.Start(runtime.WithMeterProvider(p.Meter)); err != nil {
		return nil, fmt.Errorf("runtime metrics: %w", err)
	}

	// ---- Logs ------------------------------------------------------------
	logOpts := []otlploggrpc.Option{otlploggrpc.WithEndpoint(cfg.Endpoint)}
	if cfg.Insecure {
		logOpts = append(logOpts, otlploggrpc.WithInsecure())
	}
	logExp, err := otlploggrpc.New(ctx, logOpts...)
	if err != nil {
		return nil, fmt.Errorf("log exporter: %w", err)
	}
	p.Logger = sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExp,
			sdklog.WithExportInterval(2*time.Second))),
	)
	p.shutdowns = append(p.shutdowns, p.Logger.Shutdown)

	return p, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
