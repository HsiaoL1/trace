package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func uploadLogFile(t *testing.T, ws *WebServer, filename, content string) *httptest.ResponseRecorder {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("创建表单文件失败: %v", err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatalf("写入表单文件失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭表单写入器失败: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files/upload", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	ws.handleUploadFile(rec, req)
	return rec
}

func TestUploadRejectsTraversalExtensionAndOverwrite(t *testing.T) {
	t.Setenv("LOG_WEB_TOKEN", "")
	t.Setenv("LOG_WEB_ALLOWED_ORIGINS", "")

	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	ws := NewWebServer(logDir, "0")

	// safeJoin 直接拒绝遍历
	if _, err := ws.safeJoin("../evil.log"); err == nil {
		t.Fatal("safeJoin 应拒绝路径遍历")
	}

	// 上传遍历文件名，不能逃逸到日志目录之外
	rec := uploadLogFile(t, ws, "../evil.log", "evil")
	if _, err := os.Stat(filepath.Join(root, "evil.log")); !os.IsNotExist(err) {
		t.Fatalf("上传文件逃逸到了日志目录之外")
	}
	_ = rec

	// 上传带反斜杠的非法文件名应被拒绝
	rec = uploadLogFile(t, ws, `..\evil.log`, "evil")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("期望非法文件名返回 400，实际 %d", rec.Code)
	}

	// 非日志扩展名拒绝
	rec = uploadLogFile(t, ws, "notes.txt", "hello")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("期望非日志文件返回 400，实际 %d", rec.Code)
	}

	// 正常上传成功
	rec = uploadLogFile(t, ws, "new.log", "hello")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望上传成功返回 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var resp LogViewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("上传响应异常: err=%v body=%s", err, rec.Body.String())
	}

	// 重复上传不可覆盖已有文件
	rec = uploadLogFile(t, ws, "new.log", "overwrite")
	if rec.Code != http.StatusConflict {
		t.Fatalf("期望重复上传返回 409，实际 %d: %s", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(logDir, "new.log"))
	if err != nil {
		t.Fatalf("读取上传文件失败: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("已有文件被覆盖: %s", string(data))
	}
}

func TestAPIv1AuthCORSAndRoutes(t *testing.T) {
	t.Setenv("LOG_WEB_TOKEN", "secret-token")
	t.Setenv("LOG_WEB_ALLOWED_ORIGINS", "https://allowed.example")

	dir := t.TempDir()
	ws := NewWebServer(dir, "0")
	NewAPIServer(ws).SetupAPIRoutes()

	doRequest := func(method, path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		ws.mux.ServeHTTP(rec, req)
		return rec
	}

	// 未携带 token 拒绝访问
	rec := doRequest(http.MethodGet, "/api/v1/health", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("期望未授权返回 401，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// Bearer token 通过
	rec = doRequest(http.MethodGet, "/api/v1/health", map[string]string{
		"Authorization": "Bearer secret-token",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "healthy") {
		t.Fatalf("Bearer 鉴权失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// X-API-Token 通过
	rec = doRequest(http.MethodGet, "/api/v1/health", map[string]string{
		"X-API-Token": "secret-token",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("X-API-Token 鉴权失败: code=%d", rec.Code)
	}

	// 允许的 Origin 预检成功且返回 CORS 头
	rec = doRequest(http.MethodOptions, "/api/v1/health", map[string]string{
		"Origin": "https://allowed.example",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望预检返回 204，实际 %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://allowed.example" {
		t.Fatalf("允许的 Origin 未返回 CORS 头: %v", rec.Header())
	}

	// 未允许的 Origin 预检被拒绝且不返回 CORS 头
	rec = doRequest(http.MethodOptions, "/api/v1/health", map[string]string{
		"Origin": "https://evil.example",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("期望非法 Origin 预检返回 403，实际 %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("非法 Origin 不应返回 CORS 头")
	}

	// 默认不放开任意 Origin
	rec = doRequest(http.MethodGet, "/api/v1/health", map[string]string{
		"X-API-Token": "secret-token",
		"Origin":      "https://evil.example",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("请求本身应成功，实际 %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("未配置的 Origin 不应返回 CORS 头")
	}
}

func TestRateLimitSharedByHostIgnoresPort(t *testing.T) {
	t.Setenv("LOG_WEB_TOKEN", "")
	t.Setenv("LOG_WEB_ALLOWED_ORIGINS", "")
	ws := NewWebServer(t.TempDir(), "0")
	handler := ws.rateLimitHandler(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	for i := 0; i < 100; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = fmt.Sprintf("10.0.0.1:%d", 40000+i)
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次请求应通过，实际 %d", i, rec.Code)
		}
	}

	// 同一 IP 不同端口共享限流桶
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:50000"
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("同一 IP 不同端口应触发限流，实际 %d", rec.Code)
	}

	// 不同 IP 不受影响
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.2:40000"
	rec = httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("不同 IP 不应被限流，实际 %d", rec.Code)
	}
}

func TestLogContentCacheHandlesRemovedFile(t *testing.T) {
	t.Setenv("LOG_WEB_TOKEN", "")
	dir := t.TempDir()
	logFile := filepath.Join(dir, "a.log")
	if err := os.WriteFile(logFile, []byte("line1\n"), 0644); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}
	ws := NewWebServer(dir, "0")

	call := func() LogViewResponse {
		req := httptest.NewRequest(http.MethodGet, "/api/files/content/a.log", nil)
		rec := httptest.NewRecorder()
		ws.getLogContent(rec, req, "a.log")
		var resp LogViewResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		return resp
	}

	if resp := call(); !resp.Success {
		t.Fatalf("首次读取应成功: %+v", resp)
	}
	if err := os.Remove(logFile); err != nil {
		t.Fatalf("删除文件失败: %v", err)
	}
	if resp := call(); resp.Success {
		t.Fatalf("文件删除后读取应失败而不是 panic")
	}
}

func TestAPIv1FileContentRejectsTraversal(t *testing.T) {
	t.Setenv("LOG_WEB_TOKEN", "")
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	secretPath := filepath.Join(root, "secret.log")
	if err := os.WriteFile(secretPath, []byte("top-secret"), 0644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}

	ws := NewWebServer(logDir, "0")
	api := NewAPIServer(ws)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/files/content/x", nil)
	req.URL.Path = "/api/v1/files/content/../../secret.log"
	rec := httptest.NewRecorder()
	api.handleGetFileContent(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("期望路径遍历返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "top-secret") {
		t.Fatalf("不应读取到日志目录外的文件")
	}
}
