package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

const instrumentationName = "github.com/hungtran84/glab-api"

// Provider holds the optional OpenTelemetry SDK providers. When
// OTEL_EXPORTER_OTLP_ENDPOINT is unset, Enabled is false and Shutdown is a no-op.
type Provider struct {
	Enabled        bool
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	loggerProvider *sdklog.LoggerProvider
}

var (
	activeLabsCount atomic.Int64
	labStartCounter metric.Int64Counter
	labReadyHist    metric.Float64Histogram
	labIntCounter   metric.Int64Counter
	coinsDebitCnt   metric.Int64Counter
	coinsRefundCnt  metric.Int64Counter
)

// Init configures OpenTelemetry traces, metrics and logs when
// OTEL_EXPORTER_OTLP_ENDPOINT is set. When unset, returns a disabled Provider
// and leaves global providers untouched.
func Init(ctx context.Context, serviceName, serviceVersion string) (*Provider, error) {
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if endpoint == "" {
		return &Provider{Enabled: false}, nil
	}
	if envName := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); envName != "" {
		serviceName = envName
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
			semconv.ServiceNamespace("glab-platform"),
		),
	)
	if err != nil {
		return nil, err
	}

	hostPort, insecure := parseOTLPEndpoint(endpoint)

	traceOpts := []otlptracehttp.Option{otlptracehttp.WithEndpoint(hostPort)}
	metricOpts := []otlpmetrichttp.Option{otlpmetrichttp.WithEndpoint(hostPort)}
	logOpts := []otlploghttp.Option{otlploghttp.WithEndpoint(hostPort)}
	if insecure {
		traceOpts = append(traceOpts, otlptracehttp.WithInsecure())
		metricOpts = append(metricOpts, otlpmetrichttp.WithInsecure())
		logOpts = append(logOpts, otlploghttp.WithInsecure())
	}

	traceExp, err := otlptracehttp.New(ctx, traceOpts...)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExp),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	metricExp, err := otlpmetrichttp.New(ctx, metricOpts...)
	if err != nil {
		_ = tp.Shutdown(ctx)
		return nil, err
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(15*time.Second))),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(mp)

	logExp, err := otlploghttp.New(ctx, logOpts...)
	if err != nil {
		_ = tp.Shutdown(ctx)
		_ = mp.Shutdown(ctx)
		return nil, err
	}
	lp := sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExp)),
		sdklog.WithResource(res),
	)
	global.SetLoggerProvider(lp)

	if err := initMetrics(mp.Meter(instrumentationName)); err != nil {
		_ = tp.Shutdown(ctx)
		_ = mp.Shutdown(ctx)
		_ = lp.Shutdown(ctx)
		return nil, err
	}

	return &Provider{
		Enabled:        true,
		tracerProvider: tp,
		meterProvider:  mp,
		loggerProvider: lp,
	}, nil
}

func parseOTLPEndpoint(raw string) (string, bool) {
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			return u.Host, u.Scheme == "http"
		}
	}
	return raw, true
}

func initMetrics(m metric.Meter) error {
	var err error
	if labStartCounter, err = m.Int64Counter("kubelab_lab_start_total",
		metric.WithDescription("Total lab start attempts by result")); err != nil {
		return err
	}
	if labReadyHist, err = m.Float64Histogram("kubelab_lab_ready_seconds",
		metric.WithDescription("Seconds from lab creation until Ready"),
		metric.WithUnit("s")); err != nil {
		return err
	}
	if labIntCounter, err = m.Int64Counter("kubelab_lab_interrupted_total",
		metric.WithDescription("Total labs interrupted by node preemption or failure")); err != nil {
		return err
	}
	if coinsDebitCnt, err = m.Int64Counter("kubelab_coins_debited_total",
		metric.WithDescription("Total coins debited for lab starts")); err != nil {
		return err
	}
	if coinsRefundCnt, err = m.Int64Counter("kubelab_coins_refunded_total",
		metric.WithDescription("Total coins refunded")); err != nil {
		return err
	}
	_, err = m.Int64ObservableGauge("kubelab_active_labs",
		metric.WithDescription("Current number of active LabSessions"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(activeLabsCount.Load())
			return nil
		}))
	return err
}

// Shutdown flushes and closes all active OTel providers.
func (p *Provider) Shutdown(ctx context.Context) error {
	if p == nil || !p.Enabled {
		return nil
	}
	var errs []error
	if p.loggerProvider != nil {
		errs = append(errs, p.loggerProvider.Shutdown(ctx))
	}
	if p.meterProvider != nil {
		errs = append(errs, p.meterProvider.Shutdown(ctx))
	}
	if p.tracerProvider != nil {
		errs = append(errs, p.tracerProvider.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

// NewLogger wraps a stdout slog handler so every record gets trace_id/span_id
// from ctx, and when OTLP logging is enabled also ships records to the OTLP log bridge.
func NewLogger(stdout slog.Handler, p *Provider, serviceName string) *slog.Logger {
	h := &traceHandler{next: stdout}
	if p != nil && p.Enabled && p.loggerProvider != nil {
		otelH := otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(p.loggerProvider))
		return slog.New(&fanoutHandler{handlers: []slog.Handler{h, otelH}})
	}
	return slog.New(h)
}

type traceHandler struct{ next slog.Handler }

func (h *traceHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	return h.next.Enabled(ctx, lvl)
}
func (h *traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.next.Handle(ctx, r)
}
func (h *traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &traceHandler{next: h.next.WithAttrs(attrs)}
}
func (h *traceHandler) WithGroup(name string) slog.Handler {
	return &traceHandler{next: h.next.WithGroup(name)}
}

type fanoutHandler struct{ handlers []slog.Handler }

func (f *fanoutHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	for _, h := range f.handlers {
		if h.Enabled(ctx, lvl) {
			return true
		}
	}
	return false
}
func (f *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var firstErr error
	for _, h := range f.handlers {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
func (f *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		out[i] = h.WithAttrs(attrs)
	}
	return &fanoutHandler{handlers: out}
}
func (f *fanoutHandler) WithGroup(name string) slog.Handler {
	out := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		out[i] = h.WithGroup(name)
	}
	return &fanoutHandler{handlers: out}
}

// Tracer returns the package tracer.
func Tracer() trace.Tracer {
	return otel.Tracer(instrumentationName)
}

// SafeUserID returns a non-PII user identifier for telemetry attributes.
// If the input looks like an email address, it is hashed with SHA-256 (16 hex chars).
func SafeUserID(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	if v == "" {
		return ""
	}
	if strings.Contains(v, "@") {
		sum := sha256.Sum256([]byte(v))
		return "u_" + hex.EncodeToString(sum[:8])
	}
	return v
}

func RecordLabStart(ctx context.Context, result, scenarioID string) {
	if labStartCounter == nil {
		return
	}
	labStartCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("result", result),
		attribute.String("scenario_id", scenarioID),
	))
}

func RecordLabReady(ctx context.Context, seconds float64, scenarioID string) {
	if labReadyHist == nil || seconds < 0 {
		return
	}
	labReadyHist.Record(ctx, seconds, metric.WithAttributes(
		attribute.String("scenario_id", scenarioID),
	))
}

func RecordLabInterrupted(ctx context.Context, scenarioID string) {
	if labIntCounter == nil {
		return
	}
	labIntCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("scenario_id", scenarioID),
	))
}

func RecordCoinsDebited(ctx context.Context, amount int, scenarioID string) {
	if coinsDebitCnt == nil || amount <= 0 {
		return
	}
	coinsDebitCnt.Add(ctx, int64(amount), metric.WithAttributes(
		attribute.String("scenario_id", scenarioID),
	))
}

func RecordCoinsRefunded(ctx context.Context, amount int, reason string) {
	if coinsRefundCnt == nil || amount <= 0 {
		return
	}
	coinsRefundCnt.Add(ctx, int64(amount), metric.WithAttributes(
		attribute.String("reason", reason),
	))
}

func SetActiveLabs(n int64) {
	activeLabsCount.Store(n)
}
