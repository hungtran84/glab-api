# Changelog
## [0.8.0] - 2026-12-31

### Added
- Optional OpenTelemetry instrumentation behind OTEL_EXPORTER_OTLP_ENDPOINT (traces, metrics, and OTLP log bridge; no-op when unset).
- HTTP server tracing/metrics via otelhttp, Kubernetes LabSession client spans, and trace context injection (trace_id, span_id) into structured JSON logs.
- Custom platform metrics: kubelab_lab_start_total{result,scenario_id}, kubelab_lab_ready_seconds, kubelab_lab_interrupted_total, kubelab_coins_debited_total, kubelab_coins_refunded_total, and kubelab_active_labs.
- Non-PII span and log attributes (user_id, lab_run_id, labsession, scenario_id) with email hashing fallback.

