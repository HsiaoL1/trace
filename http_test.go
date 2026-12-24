package trace

import (
	"context"
	"fmt"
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

func withSDKTracerProvider(t *testing.T) *sdktrace.TracerProvider {
	t.Helper()
	oldProvider := otel.GetTracerProvider()
	oldPropagator := otel.GetTextMapPropagator()

	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	t.Cleanup(func() {
		otel.SetTracerProvider(oldProvider)
		otel.SetTextMapPropagator(oldPropagator)
		_ = tp.Shutdown(context.Background())
	})
	return tp
}

func TestOpenTelemetryMiddlewareUnifiesTraceContext(t *testing.T) {
	withSDKTracerProvider(t)

	const traceHex = "0102030405060708090a0b0c0d0e0f10"
	const parentSpanHex = "0102030405060708"

	var got TraceContext
	var spanValid bool
	var spanTraceID string
	var hasFlusher bool

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = GetTraceContextFromContext(r.Context())
		sc := oteltrace.SpanContextFromContext(r.Context())
		spanValid = sc.IsValid()
		spanTraceID = sc.TraceID().String()
		_, hasFlusher = w.(http.Flusher)
		w.WriteHeader(http.StatusNoContent)
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/hello", handler)

	req := httptest.NewRequest(http.MethodGet, "/hello?token=secret", nil)
	req.Header.Set("traceparent", fmt.Sprintf("00-%s-%s-01", traceHex, parentSpanHex))
	rec := httptest.NewRecorder()

	OpenTelemetryMiddleware(mux).ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望状态码 204，实际 %d", rec.Code)
	}
	if !spanValid {
		t.Fatal("handler 中应存在有效的 OTel span")
	}
	if spanTraceID != traceHex {
		t.Fatalf("OTel TraceID 应与 traceparent 一致: 期望 %s 实际 %s", traceHex, spanTraceID)
	}
	if got.TraceID != traceHex {
		t.Fatalf("自定义 TraceID 应与 OTel 一致: 期望 %s 实际 %s", traceHex, got.TraceID)
	}
	if got.ParentSpanID != parentSpanHex {
		t.Fatalf("ParentSpanID 应来自 traceparent: 期望 %s 实际 %s", parentSpanHex, got.ParentSpanID)
	}
	if got.SpanID == "" || got.SpanID == parentSpanHex {
		t.Fatalf("SpanID 应为新的子 span: %s", got.SpanID)
	}
	if rec.Header().Get(TraceIDHeader) != traceHex || rec.Header().Get(SpanIDHeader) != got.SpanID {
		t.Fatalf("响应头应回传统一后的追踪上下文: %v", rec.Header())
	}
	if !hasFlusher {
		t.Fatal("中间件包装的 ResponseWriter 应支持 Flusher")
	}
}

func TestHTTPMiddlewareDerivesFromW3CAndLegacyHeaders(t *testing.T) {
	oldProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(oteltrace.NewNoopTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(oldProvider) })

	const traceHex = "1112131415161718191a1b1c1d1e1f20"
	const parentSpanHex = "1112131415161718"

	t.Run("w3c", func(t *testing.T) {
		var got TraceContext
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = GetTraceContextFromContext(r.Context())
		})
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("traceparent", fmt.Sprintf("00-%s-%s-01", traceHex, parentSpanHex))
		rec := httptest.NewRecorder()
		HTTPMiddleware(handler).ServeHTTP(rec, req)

		if got.TraceID != traceHex {
			t.Fatalf("TraceID 应复用 traceparent: 期望 %s 实际 %s", traceHex, got.TraceID)
		}
		if got.ParentSpanID != parentSpanHex {
			t.Fatalf("ParentSpanID 应为上游 span: 期望 %s 实际 %s", parentSpanHex, got.ParentSpanID)
		}
		if got.SpanID == "" || got.SpanID == parentSpanHex {
			t.Fatalf("应生成新的 SpanID: %s", got.SpanID)
		}
		if rec.Header().Get(TraceIDHeader) != traceHex {
			t.Fatalf("响应头 TraceID 不一致: %s", rec.Header().Get(TraceIDHeader))
		}
	})

	t.Run("legacy", func(t *testing.T) {
		var got TraceContext
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = GetTraceContextFromContext(r.Context())
		})
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(TraceIDHeader, "legacy-trace")
		req.Header.Set(SpanIDHeader, "legacy-parent")
		rec := httptest.NewRecorder()
		HTTPMiddleware(handler).ServeHTTP(rec, req)

		if got.TraceID != "legacy-trace" || got.ParentSpanID != "legacy-parent" {
			t.Fatalf("自定义头部兼容模式异常: %+v", got)
		}
		if got.SpanID == "" || got.SpanID == "legacy-parent" {
			t.Fatalf("应生成新的子 SpanID: %s", got.SpanID)
		}
	})
}

func TestTracedHTTPClientPropagatesUnifiedContext(t *testing.T) {
	withSDKTracerProvider(t)

	type capturedHeaders struct {
		traceparent, traceID, spanID, parentSpanID string
	}
	captured := make(chan capturedHeaders, 2)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured <- capturedHeaders{
			traceparent:  r.Header.Get("traceparent"),
			traceID:      r.Header.Get(TraceIDHeader),
			spanID:       r.Header.Get(SpanIDHeader),
			parentSpanID: r.Header.Get(ParentSpanIDHeader),
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	parentCtx, parentSpan := StartSpan(context.Background(), "parent")
	defer parentSpan.End()
	parentSC := parentSpan.SpanContext()

	client := NewTracedHTTPClient(2 * time.Second)
	for i := 0; i < 2; i++ {
		resp, err := client.Get(parentCtx, server.URL)
		if err != nil {
			t.Fatalf("第 %d 次请求失败: %v", i, err)
		}
		resp.Body.Close()
	}

	first := <-captured
	second := <-captured

	if first.traceID != parentSC.TraceID().String() {
		t.Fatalf("TraceID 应与父 span 一致: 期望 %s 实际 %s", parentSC.TraceID(), first.traceID)
	}
	if first.parentSpanID != parentSC.SpanID().String() {
		t.Fatalf("ParentSpanID 应为父 span ID: 期望 %s 实际 %s", parentSC.SpanID(), first.parentSpanID)
	}
	if first.spanID == "" || first.spanID == parentSC.SpanID().String() {
		t.Fatalf("应创建新的客户端子 span: %s", first.spanID)
	}
	if second.spanID == "" || second.spanID == first.spanID {
		t.Fatalf("多次出站调用应使用不同的 SpanID: first=%s second=%s", first.spanID, second.spanID)
	}
	if !strings.Contains(first.traceparent, first.traceID) || !strings.Contains(first.traceparent, first.spanID) {
		t.Fatalf("traceparent 应包含相同的 TraceID/SpanID: %s", first.traceparent)
	}
}

func TestSetTraceIDAndSpanIDToHttpHeader(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://example.com", nil)
	if err != nil {
		t.Fatalf("创建请求失败: %v", err)
	}
	ctx := WithHttpRequest(context.Background(), req)
	SetTraceIDToHttpHeader(ctx, "trace-1")
	SetSpanIDToHttpHeader(ctx, "span-1")

	if req.Header.Get(TraceIDHeader) != "trace-1" || req.Header.Get(SpanIDHeader) != "span-1" {
		t.Fatalf("设置自定义追踪头失败: %v", req.Header)
	}
}
