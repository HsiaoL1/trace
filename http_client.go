package trace

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TracedHTTPClient 带追踪功能的HTTP客户端
type TracedHTTPClient struct {
	client *http.Client
}

// NewTracedHTTPClient 创建新的带追踪功能的HTTP客户端
func NewTracedHTTPClient(timeout time.Duration) *TracedHTTPClient {
	return &TracedHTTPClient{
		client: &http.Client{
			Timeout: timeout,
		},
	}
}

// Do 执行HTTP请求，自动传递追踪上下文
func (c *TracedHTTPClient) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}
	if req.URL == nil {
		return nil, fmt.Errorf("request URL cannot be nil")
	}

	parentSC := trace.SpanContextFromContext(ctx)

	// 创建HTTP客户端span
	ctx, span := StartHTTPClientSpan(ctx, req.Method, req.URL.String())

	// 同一次出站调用应使用新的子 span ID，并与 OTel trace 保持一致
	var traceCtx TraceContext
	if clientSC := span.SpanContext(); clientSC.IsValid() {
		traceCtx = TraceContext{
			TraceID: clientSC.TraceID().String(),
			SpanID:  clientSC.SpanID().String(),
		}
		if parentSC.IsValid() {
			traceCtx.ParentSpanID = parentSC.SpanID().String()
		}
	} else {
		// 未初始化 TracerProvider 时退回自定义追踪上下文
		existing := GetTraceContextFromContext(ctx)
		if existing.IsValid() {
			traceCtx = CreateChildSpan(existing)
		} else {
			traceCtx = CreateRootSpan()
		}
	}

	ctx = WithTraceContext(ctx, traceCtx)
	InjectTraceContext(ctx, req)
	setTraceContextHeaders(req.Header, traceCtx)

	// 执行HTTP请求
	resp, err := c.client.Do(req.WithContext(ctx))

	// 完成span（内部会调用 span.End，只结束一次）
	FinishHTTPClientSpan(span, resp, err)

	return resp, err
}

// Get 执行GET请求
func (c *TracedHTTPClient) Get(ctx context.Context, url string) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if url == "" {
		return nil, fmt.Errorf("URL cannot be empty")
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GET request: %w", err)
	}
	return c.Do(ctx, req)
}

// Post 执行POST请求
func (c *TracedHTTPClient) Post(ctx context.Context, url, contentType string, body io.Reader) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if url == "" {
		return nil, fmt.Errorf("URL cannot be empty")
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create POST request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	return c.Do(ctx, req)
}

// deriveTraceContext 从请求中派生统一的追踪上下文：
// 优先复用已有 OTel span（外层中间件创建），其次解析 W3C traceparent，最后退回自定义头部
func deriveTraceContext(r *http.Request) (context.Context, TraceContext) {
	ctx := r.Context()

	// 已有有效的 OTel span，直接与之对齐
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		traceCtx := TraceContext{
			TraceID: sc.TraceID().String(),
			SpanID:  sc.SpanID().String(),
		}
		return WithTraceContext(ctx, traceCtx), traceCtx
	}

	// 尝试从 W3C traceparent 提取父上下文，保持 TraceID 一致
	propagator := otel.GetTextMapPropagator()
	extracted := propagator.Extract(ctx, propagation.HeaderCarrier(r.Header))
	if parentSC := trace.SpanContextFromContext(extracted); parentSC.IsValid() {
		traceCtx := TraceContext{
			TraceID:      parentSC.TraceID().String(),
			SpanID:       GenerateSpanID().String(),
			ParentSpanID: parentSC.SpanID().String(),
		}
		return WithTraceContext(extracted, traceCtx), traceCtx
	}

	// 退回自定义 header 兼容模式
	traceCtx := GetTraceContextFromHttpHeader(r)
	if !traceCtx.IsValid() {
		traceCtx = CreateRootSpan()
	} else {
		traceCtx = CreateChildSpan(traceCtx)
	}
	return WithTraceContext(ctx, traceCtx), traceCtx
}

// HTTPMiddleware HTTP中间件，用于自动处理追踪上下文
// 注意：推荐使用 OpenTelemetryMiddleware 更标准的中间件
func HTTPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next == nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}

		ctx, traceCtx := deriveTraceContext(r)
		ctx = WithHttpRequest(ctx, r)

		// 将追踪信息添加到响应头部
		setTraceContextHeaders(w.Header(), traceCtx)

		// 使用新的context处理请求
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ExtractTraceContext 从HTTP请求中提取追踪上下文并注入到context
func ExtractTraceContext(r *http.Request) context.Context {
	ctx, _ := deriveTraceContext(r)
	ctx = WithHttpRequest(ctx, r)
	return ctx
}

// LogTraceContext 记录追踪上下文信息（用于调试）
func LogTraceContext(ctx context.Context, operation string) {
	traceCtx := GetTraceContextFromContext(ctx)
	if traceCtx.IsValid() {
		log.Printf("[TRACE] %s - %s", operation, traceCtx.String())
	}
}
