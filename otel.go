package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// setupOTel initializes trace, metric, and log providers backed by OTLP exporters.
// All configuration is driven by standard OTel environment variables — no code changes needed:
//
//	OTEL_EXPORTER_OTLP_ENDPOINT    collector base URL, e.g. https://<env>.live.dynatrace.com/api/v2/otlp
//	OTEL_EXPORTER_OTLP_HEADERS     comma-separated key=value auth headers, e.g. Authorization=Api-Token dt0c01.xxx
//	OTEL_EXPORTER_OTLP_PROTOCOL    grpc (default) | http/protobuf
//	OTEL_SERVICE_NAME               service.name resource attribute (default: weather-service)
//	OTEL_RESOURCE_ATTRIBUTES        additional resource attributes, e.g. deployment.environment=production
//
// Per-signal overrides follow the OTel spec (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, etc.).
// If OTEL_EXPORTER_OTLP_ENDPOINT is not set, OTel is disabled and the global providers
// remain as no-ops so no connection attempts or blocking exports occur.
func setupOTel(ctx context.Context) (func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return noop, nil
	}

	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithProcess(),
		resource.WithOS(),
		resource.WithHost(),
		resource.WithAttributes(semconv.ServiceName(envOrDefault("OTEL_SERVICE_NAME", "weather-service"))),
	)
	if err != nil {
		return nil, fmt.Errorf("otel resource: %w", err)
	}

	proto := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")))
	useHTTP := proto == "http/protobuf" || proto == "http/json"

	tp, err := buildTraceProvider(ctx, res, useHTTP)
	if err != nil {
		return nil, err
	}
	otel.SetTracerProvider(tp)

	mp, err := buildMeterProvider(ctx, res, useHTTP)
	if err != nil {
		return nil, err
	}
	otel.SetMeterProvider(mp)

	lp, err := buildLogProvider(ctx, res, useHTTP)
	if err != nil {
		return nil, err
	}
	global.SetLoggerProvider(lp)

	return func(ctx context.Context) error {
		type shutdowner interface{ Shutdown(context.Context) error }
		var errs []string
		for _, s := range []shutdowner{tp, mp, lp} {
			if e := s.Shutdown(ctx); e != nil {
				errs = append(errs, e.Error())
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("otel shutdown: %s", strings.Join(errs, "; "))
		}
		return nil
	}, nil
}

func buildTraceProvider(ctx context.Context, res *resource.Resource, useHTTP bool) (*sdktrace.TracerProvider, error) {
	var exp sdktrace.SpanExporter
	var err error
	if useHTTP {
		exp, err = otlptracehttp.New(ctx)
	} else {
		exp, err = otlptracegrpc.New(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("trace exporter: %w", err)
	}
	return sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	), nil
}

func buildMeterProvider(ctx context.Context, res *resource.Resource, useHTTP bool) (*sdkmetric.MeterProvider, error) {
	var exp sdkmetric.Exporter
	var err error
	if useHTTP {
		exp, err = otlpmetrichttp.New(ctx)
	} else {
		exp, err = otlpmetricgrpc.New(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("metric exporter: %w", err)
	}
	return sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)),
		sdkmetric.WithResource(res),
	), nil
}

func buildLogProvider(ctx context.Context, res *resource.Resource, useHTTP bool) (*sdklog.LoggerProvider, error) {
	var exp sdklog.Exporter
	var err error
	if useHTTP {
		exp, err = otlploghttp.New(ctx)
	} else {
		exp, err = otlploggrpc.New(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("log exporter: %w", err)
	}
	// SimpleProcessor exports each record synchronously, which is critical for
	// short-lived or crashing processes — a BatchProcessor would lose records
	// that haven't been flushed when the process exits.
	return sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)),
		sdklog.WithResource(res),
	), nil
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// otelLogWriter captures all process log output (including system-level I/O from the
// stdlib log package) and emits each line as a structured OTel log record. It also
// mirrors output to stderr so logs remain visible in the terminal.
//
// Usage:
//
//	log.SetOutput(newOtelLogWriter())
type otelLogWriter struct {
	logger otellog.Logger
}

func newOtelLogWriter() *otelLogWriter {
	return &otelLogWriter{logger: global.Logger("io.system")}
}

func (w *otelLogWriter) Write(p []byte) (int, error) {
	_, _ = os.Stderr.Write(p) // tee to stderr so logs are still visible
	scanner := bufio.NewScanner(bytes.NewReader(p))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var rec otellog.Record
		rec.SetTimestamp(time.Now())
		rec.SetBody(attribute.StringValue(stripStdlogPrefix(line)))
		rec.SetSeverity(inferSeverity(line))
		w.logger.Emit(context.Background(), rec)
	}
	return len(p), nil
}

// stripStdlogPrefix removes the stdlib log timestamp "YYYY/MM/DD HH:MM:SS " added
// by log.LstdFlags (the default flag set) so the OTel body contains only the message.
func stripStdlogPrefix(s string) string {
	if len(s) >= 20 && s[4] == '/' && s[7] == '/' && s[10] == ' ' && s[13] == ':' && s[16] == ':' && s[19] == ' ' {
		return s[20:]
	}
	return s
}

func inferSeverity(line string) otellog.Severity {
	l := strings.ToLower(line)
	switch {
	case strings.Contains(l, "fatal") || strings.Contains(l, "panic"):
		return otellog.SeverityFatal
	case strings.Contains(l, "error"):
		return otellog.SeverityError
	case strings.Contains(l, "warn"):
		return otellog.SeverityWarn
	default:
		return otellog.SeverityInfo
	}
}
