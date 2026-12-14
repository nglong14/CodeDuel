package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/nglong14/CodeDuel/internal/config"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

type Telemetry struct {
	server  *http.Server
	metrics *sdkmetric.MeterProvider
	traces  *sdktrace.TracerProvider
	logs    *sdklog.LoggerProvider
}

func StartTelemetry(ctx context.Context, cfg config.TelemetryConfig, role string, stdout *slog.Logger) (*Telemetry, error) {
	if err := validateEndpoint("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", cfg.TracesEndpoint); err != nil {
		return nil, err
	}
	if err := validateEndpoint("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", cfg.LogsEndpoint); err != nil {
		return nil, err
	}
	resource := resource.NewSchemaless(attribute.String("service.name", "codeduel-"+role))
	t := &Telemetry{}
	if err := t.start(ctx, cfg, resource, stdout); err != nil {
		_ = t.Close()
		return nil, err
	}
	if t.traces != nil || t.logs != nil || t.metrics != nil {
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			stdout.Warn("telemetry export failed", "err", err)
		}))
	}
	if t.traces != nil {
		otel.SetTracerProvider(t.traces)
	}
	if t.metrics != nil {
		otel.SetMeterProvider(t.metrics)
	}
	return t, nil
}

func (t *Telemetry) start(ctx context.Context, cfg config.TelemetryConfig, resource *resource.Resource, stdout *slog.Logger) error {
	if cfg.TracesEndpoint != "" {
		exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(cfg.TracesEndpoint))
		if err != nil {
			return fmt.Errorf("initialize trace exporter: %w", err)
		}
		t.traces = sdktrace.NewTracerProvider(sdktrace.WithResource(resource), sdktrace.WithBatcher(exporter))
	}
	if cfg.LogsEndpoint != "" {
		exporter, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(cfg.LogsEndpoint))
		if err != nil {
			return fmt.Errorf("initialize log exporter: %w", err)
		}
		t.logs = sdklog.NewLoggerProvider(sdklog.WithResource(resource), sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)))
	}
	if cfg.MetricsAddr == "" {
		return nil
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	exporter, err := otelprom.New(otelprom.WithRegisterer(registry), otelprom.WithoutScopeInfo())
	if err != nil {
		return fmt.Errorf("initialize metrics exporter: %w", err)
	}
	t.metrics = sdkmetric.NewMeterProvider(sdkmetric.WithResource(resource), sdkmetric.WithReader(exporter))
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	t.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.MetricsAddr)
	if err != nil {
		return fmt.Errorf("listen for metrics: %w", err)
	}
	t.server.Addr = listener.Addr().String()
	go func() {
		if err := t.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			stdout.Error("metrics server stopped", "err", err)
		}
	}()
	return nil
}

func (t *Telemetry) Logger(stdout *slog.Logger) *slog.Logger {
	if t.logs == nil {
		return stdout
	}
	handler := otelslog.NewHandler(telemetry.Scope, otelslog.WithLoggerProvider(t.logs))
	return slog.New(slog.NewMultiHandler(stdout.Handler(), exportHandler{Handler: handler, level: stdout.Handler()}))
}

// Keep detailed errors on stdout. Library errors can contain connection or request details.
type exportHandler struct {
	slog.Handler
	level slog.Handler
}

func (h exportHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.level.Enabled(ctx, level) && h.Handler.Enabled(ctx, level)
}

func (h exportHandler) Handle(ctx context.Context, r slog.Record) error {
	filtered := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(attr slog.Attr) bool {
		if attr.Key != "err" {
			filtered.AddAttrs(attr)
		}
		return true
	})
	return h.Handler.Handle(ctx, filtered)
}

func (h exportHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h exportHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

func (t *Telemetry) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	if t.server != nil {
		err = errors.Join(t.server.Shutdown(ctx), t.server.Close())
	}
	if t.metrics != nil {
		err = errors.Join(err, t.metrics.Shutdown(ctx))
	}
	if t.traces != nil {
		err = errors.Join(err, t.traces.Shutdown(ctx))
	}
	if t.logs != nil {
		err = errors.Join(err, t.logs.Shutdown(ctx))
	}
	return err
}

func validateEndpoint(name, endpoint string) error {
	if endpoint == "" {
		return nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return fmt.Errorf("%s must be an absolute HTTP or HTTPS URL without credentials, query, or fragment", name)
	}
	return nil
}
