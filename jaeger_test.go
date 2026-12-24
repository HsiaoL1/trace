package trace

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
)

func TestCreateOTLPExporterUsesFullEndpointURL(t *testing.T) {
	paths := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case paths <- r.URL.Path:
		default:
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := &JaegerConfig{
		Endpoint:    server.URL + "/custom/traces",
		ServiceName: "test-service",
		Version:     "1.0.0",
		Environment: "development",
		Enabled:     true,
	}
	exporter, err := createOTLPExporter(context.Background(), cfg)
	if err != nil {
		t.Fatalf("创建 OTLP 导出器失败: %v", err)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	_, span := tp.Tracer("test").Start(context.Background(), "test-span")
	span.End()

	select {
	case path := <-paths:
		if path != "/custom/traces" {
			t.Errorf("期望导出路径为 /custom/traces，实际为 %s", path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到 OTLP 导出请求")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tp.Shutdown(ctx)
}

func TestLoadConfigFromEnvWiresSamplingRatio(t *testing.T) {
	t.Setenv("TRACE_SAMPLING_RATIO", "0.25")

	cfg := LoadConfigFromEnv()
	if cfg.SamplingRatio != 0.25 {
		t.Fatalf("期望 Config.SamplingRatio=0.25，实际 %v", cfg.SamplingRatio)
	}
	if cfg.Jaeger.SamplingRatio != 0.25 {
		t.Fatalf("采样比例未同步到 Jaeger 配置: %v", cfg.Jaeger.SamplingRatio)
	}

	sampler := createSampler(&cfg.Jaeger)
	if !strings.Contains(sampler.Description(), "0.25") {
		t.Fatalf("采样器未使用配置比例: %s", sampler.Description())
	}
}

func TestInitJaegerDisabledStillSetsPropagator(t *testing.T) {
	cleanup, err := InitJaeger(&JaegerConfig{Enabled: false})
	if err != nil {
		t.Fatalf("初始化失败: %v", err)
	}
	defer cleanup()

	traceID := oteltrace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	spanID := oteltrace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}
	sc := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: oteltrace.FlagsSampled,
	})
	ctx := oteltrace.ContextWithSpanContext(context.Background(), sc)

	carrier := propagation.HeaderCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if carrier.Get("traceparent") == "" {
		t.Fatal("禁用导出时未设置全局传播器")
	}
}
