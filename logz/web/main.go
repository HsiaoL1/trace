package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HsiaoL1/trace/logz"
)

const (
	maxUploadSize    = 10 << 20 // 10MB
	maxLogLineBuffer = 16 << 20 // 16MB
)

type WebServer struct {
	logDir          string
	host            string
	port            string
	token           string
	allowedOrigins  map[string]bool
	fileCache       map[string]*fileCacheEntry
	cacheMutex      sync.RWMutex
	mux             *http.ServeMux
	templates       map[string]*template.Template
	server          *http.Server
	shutdownCh      chan struct{}
	shutdownOnce    sync.Once
	rateMutex       sync.Mutex
	rateRequests    map[string][]time.Time
	rateLastCleanup time.Time
}

type fileCacheEntry struct {
	content []string
	total   int
	lastMod time.Time
	expiry  time.Time
}

type FileInfo struct {
	Name         string    `json:"name"`
	Size         int64     `json:"size"`
	ModTime      time.Time `json:"mod_time"`
	IsCompressed bool      `json:"is_compressed"`
}

type LogViewResponse struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
}

func NewWebServer(logDir, port string) *WebServer {
	host := strings.TrimSpace(os.Getenv("LOG_WEB_HOST"))
	if host == "" {
		host = "127.0.0.1"
	}

	ws := &WebServer{
		logDir:         logDir,
		host:           host,
		port:           port,
		token:          strings.TrimSpace(os.Getenv("LOG_WEB_TOKEN")),
		allowedOrigins: make(map[string]bool),
		fileCache:      make(map[string]*fileCacheEntry),
		mux:            http.NewServeMux(),
		templates:      make(map[string]*template.Template),
		shutdownCh:     make(chan struct{}),
		rateRequests:   make(map[string][]time.Time),
	}

	if origins := strings.TrimSpace(os.Getenv("LOG_WEB_ALLOWED_ORIGINS")); origins != "" {
		for _, origin := range strings.Split(origins, ",") {
			origin = strings.TrimSpace(origin)
			if origin != "" {
				ws.allowedOrigins[origin] = true
			}
		}
	}

	return ws
}

func (ws *WebServer) Start() error {
	currentDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("获取当前目录失败: %v", err)
	}

	// 确定模板和静态文件的路径
	templateDir := filepath.Join(currentDir, "templates")
	staticDir := filepath.Join(currentDir, "static")
	if _, err := os.Stat(templateDir); os.IsNotExist(err) {
		templateDir = filepath.Join(currentDir, "web", "templates")
		staticDir = filepath.Join(currentDir, "web", "static")
	}
	if _, err := os.Stat(templateDir); os.IsNotExist(err) {
		return fmt.Errorf("模板目录不存在: %s", templateDir)
	}
	if err := ws.loadTemplates(templateDir); err != nil {
		return err
	}

	// 启动缓存清理协程
	go ws.cacheCleanup()

	// 静态文件服务（支持gzip压缩）
	ws.mux.Handle("/static/", ws.gzipHandler(http.StripPrefix("/static/", http.FileServer(http.Dir(staticDir)))))

	// 页面路由
	ws.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		ws.indexPage(w, r, templateDir)
	})
	ws.mux.HandleFunc("/view/", func(w http.ResponseWriter, r *http.Request) {
		filename := strings.TrimPrefix(r.URL.Path, "/view/")
		ws.viewLogPage(w, r, filename, templateDir)
	})
	ws.mux.HandleFunc("/errors", func(w http.ResponseWriter, r *http.Request) {
		ws.errorsPage(w, r, templateDir)
	})

	// 原有 API 路由
	ws.mux.HandleFunc("/api/files", ws.wrapAPI(ws.getLogFiles))
	ws.mux.HandleFunc("/api/search", ws.wrapAPI(ws.searchLogs))
	ws.mux.HandleFunc("/api/errors", ws.wrapAPI(ws.getErrorLogs))
	ws.mux.HandleFunc("/api/stats", ws.wrapAPI(ws.getLogStats))
	ws.mux.HandleFunc("/api/files/delete/", ws.wrapAPI(ws.handleDeleteFile))
	ws.mux.HandleFunc("/api/files/content/", ws.wrapAPI(ws.handleGetContent))
	ws.mux.HandleFunc("/api/files/upload", ws.wrapAPI(ws.handleUploadFile))
	ws.mux.HandleFunc("/api/logs/stream", ws.corsHandler(ws.authHandler(ws.rateLimitHandler(ws.handleLogStream))))

	// 注册 /api/v1 路由
	NewAPIServer(ws).SetupAPIRoutes()

	ws.server = &http.Server{
		Addr:           net.JoinHostPort(ws.host, ws.port),
		Handler:        ws.mux,
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   30 * time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 20, // 1MB
	}

	fmt.Printf("日志管理Web服务器启动在 http://%s\n", ws.server.Addr)
	fmt.Printf("模板目录: %s\n", templateDir)
	fmt.Printf("静态文件目录: %s\n", staticDir)
	return ws.server.ListenAndServe()
}

// wrapAPI 为普通 API 统一挂载 CORS、鉴权、限流与访问日志中间件
func (ws *WebServer) wrapAPI(next http.HandlerFunc) http.HandlerFunc {
	return ws.corsHandler(ws.authHandler(ws.rateLimitHandler(ws.logHandler(next))))
}

func (ws *WebServer) loadTemplates(templateDir string) error {
	for _, name := range []string{"index.html", "view.html", "errors.html"} {
		tmpl, err := template.ParseFiles(filepath.Join(templateDir, name))
		if err != nil {
			return fmt.Errorf("解析模板 %s 失败: %w", name, err)
		}
		ws.templates[name] = tmpl
	}
	return nil
}

func (ws *WebServer) getTemplate(templateDir, name string) (*template.Template, error) {
	if tmpl, ok := ws.templates[name]; ok && tmpl != nil {
		return tmpl, nil
	}
	return template.ParseFiles(filepath.Join(templateDir, name))
}

func (ws *WebServer) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != "DELETE" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	filename := strings.TrimPrefix(r.URL.Path, "/api/files/delete/")
	ws.deleteLogFile(w, r, filename)
}

func (ws *WebServer) handleGetContent(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimPrefix(r.URL.Path, "/api/files/content/")
	ws.getLogContent(w, r, filename)
}

func (ws *WebServer) indexPage(w http.ResponseWriter, r *http.Request, templateDir string) {
	tmpl, err := ws.getTemplate(templateDir, "index.html")
	if err != nil {
		http.Error(w, fmt.Sprintf("解析模板失败: %v", err), http.StatusInternalServerError)
		return
	}
	if err := tmpl.Execute(w, nil); err != nil {
		log.Printf("渲染首页失败: %v", err)
	}
}

func (ws *WebServer) viewLogPage(w http.ResponseWriter, r *http.Request, filename string, templateDir string) {
	tmpl, err := ws.getTemplate(templateDir, "view.html")
	if err != nil {
		http.Error(w, fmt.Sprintf("解析模板失败: %v", err), http.StatusInternalServerError)
		return
	}

	data := map[string]interface{}{
		"Filename": filename,
	}
	if err := tmpl.Execute(w, data); err != nil {
		log.Printf("渲染日志查看页失败: %v", err)
	}
}

func (ws *WebServer) errorsPage(w http.ResponseWriter, r *http.Request, templateDir string) {
	tmpl, err := ws.getTemplate(templateDir, "errors.html")
	if err != nil {
		http.Error(w, fmt.Sprintf("解析模板失败: %v", err), http.StatusInternalServerError)
		return
	}
	if err := tmpl.Execute(w, nil); err != nil {
		log.Printf("渲染错误日志页失败: %v", err)
	}
}

// validateFilename 校验日志文件名，拒绝路径遍历与非法字符
func validateFilename(filename string) error {
	if filename == "" {
		return fmt.Errorf("filename cannot be empty")
	}
	if filename == "." || filename == ".." {
		return fmt.Errorf("invalid filename")
	}
	if strings.ContainsAny(filename, `/\`) || filepath.Base(filename) != filename {
		return fmt.Errorf("filename cannot contain path separators")
	}
	if strings.ContainsRune(filename, '\x00') {
		return fmt.Errorf("filename contains invalid character")
	}
	if len(filename) > 255 {
		return fmt.Errorf("filename too long")
	}
	return nil
}

// safeJoin 安全拼接日志目录下的文件路径，并确保结果不会逃逸 logDir
func (ws *WebServer) safeJoin(filename string) (string, error) {
	if err := validateFilename(filename); err != nil {
		return "", err
	}
	fullPath := filepath.Join(ws.logDir, filename)
	rel, err := filepath.Rel(ws.logDir, fullPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid filename")
	}
	return fullPath, nil
}

func (ws *WebServer) getLogFiles(w http.ResponseWriter, r *http.Request) {
	files, err := ws.getLogFilesList()
	if err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}
	ws.sendJSONResponse(w, true, files, "")
}

func (ws *WebServer) deleteLogFile(w http.ResponseWriter, r *http.Request, filename string) {
	fullPath, err := ws.safeJoin(filename)
	if err != nil {
		ws.sendJSONResponse(w, false, nil, "无效的文件名")
		return
	}

	if err := os.Remove(fullPath); err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}

	ws.sendJSONResponse(w, true, "文件删除成功", "")
}

func (ws *WebServer) getLogContent(w http.ResponseWriter, r *http.Request, filename string) {
	fullPath, err := ws.safeJoin(filename)
	if err != nil {
		ws.sendJSONResponse(w, false, nil, "无效的文件名")
		return
	}

	// 获取查询参数
	limitStr := r.URL.Query().Get("limit")
	offsetStr := r.URL.Query().Get("offset")
	search := r.URL.Query().Get("search")

	limit := 1000 // 默认限制
	offset := 0

	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	if offsetStr != "" {
		if o, err := strconv.Atoi(offsetStr); err == nil && o >= 0 {
			offset = o
		}
	}

	content, total, err := ws.readLogFile(fullPath, limit, offset, search)
	if err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}

	result := map[string]interface{}{
		"content": content,
		"total":   total,
		"limit":   limit,
		"offset":  offset,
	}

	ws.sendJSONResponse(w, true, result, "")
}

func (ws *WebServer) searchLogs(w http.ResponseWriter, r *http.Request) {
	var request struct {
		TraceID   string    `json:"trace_id"`
		SpanID    string    `json:"span_id"`
		Level     string    `json:"level"`
		Service   string    `json:"service"`
		Message   string    `json:"message"`
		StartTime time.Time `json:"start_time"`
		EndTime   time.Time `json:"end_time"`
		Limit     int       `json:"limit"`
		Offset    int       `json:"offset"`
		UseIndex  bool      `json:"use_index"`
	}

	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}

	query := logz.LogQuery{
		TraceID:   request.TraceID,
		SpanID:    request.SpanID,
		Level:     request.Level,
		Service:   request.Service,
		Message:   request.Message,
		StartTime: request.StartTime,
		EndTime:   request.EndTime,
		Limit:     request.Limit,
		Offset:    request.Offset,
		UseIndex:  request.UseIndex,
	}

	result, err := logz.QueryLogs(query, ws.logDir)
	if err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}

	ws.sendJSONResponse(w, true, result, "")
}

func (ws *WebServer) getErrorLogs(w http.ResponseWriter, r *http.Request) {
	limit, offset := parsePagination(r, 100)

	query := logz.LogQuery{
		Level:    "error",
		Limit:    limit,
		Offset:   offset,
		UseIndex: true,
	}

	result, err := logz.QueryLogs(query, ws.logDir)
	if err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}

	ws.sendJSONResponse(w, true, result, "")
}

func (ws *WebServer) getLogStats(w http.ResponseWriter, r *http.Request) {
	stats, err := logz.GetLogStats(ws.logDir)
	if err != nil {
		ws.sendJSONResponse(w, false, nil, err.Error())
		return
	}

	ws.sendJSONResponse(w, true, stats, "")
}

func (ws *WebServer) readLogFile(filePath string, limit, offset int, search string) ([]string, int, error) {
	// 检查缓存
	cacheKey := fmt.Sprintf("%s:%d:%d:%s", filePath, limit, offset, search)
	ws.cacheMutex.RLock()
	if entry, exists := ws.fileCache[cacheKey]; exists && time.Now().Before(entry.expiry) {
		if stat, err := os.Stat(filePath); err == nil && !stat.ModTime().After(entry.lastMod) {
			ws.cacheMutex.RUnlock()
			return entry.content, entry.total, nil
		}
	}
	ws.cacheMutex.RUnlock()

	// 读取文件
	content, total, err := ws.readFileContent(filePath, limit, offset, search)
	if err != nil {
		return nil, 0, err
	}

	// 更新缓存
	ws.cacheMutex.Lock()
	var lastMod time.Time
	if stat, err := os.Stat(filePath); err == nil {
		lastMod = stat.ModTime()
	}
	if len(ws.fileCache) > 500 {
		ws.fileCache = make(map[string]*fileCacheEntry)
	}
	ws.fileCache[cacheKey] = &fileCacheEntry{
		content: content,
		total:   total,
		lastMod: lastMod,
		expiry:  time.Now().Add(5 * time.Minute), // 5分钟缓存
	}
	ws.cacheMutex.Unlock()

	return content, total, nil
}

func (ws *WebServer) readFileContent(filePath string, limit, offset int, search string) ([]string, int, error) {
	var reader *bufio.Scanner
	file, err := os.Open(filePath)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()

	if strings.HasSuffix(filePath, ".gz") {
		gzReader, err := gzip.NewReader(file)
		if err != nil {
			return nil, 0, err
		}
		defer gzReader.Close()
		reader = bufio.NewScanner(gzReader)
	} else {
		reader = bufio.NewScanner(file)
	}

	// 设置更大的缓冲区，避免长日志行被截断
	buf := make([]byte, 0, 64*1024)
	reader.Buffer(buf, maxLogLineBuffer)

	var lines []string
	var total int
	var matched int

	for reader.Scan() {
		line := reader.Text()
		total++

		// 应用搜索过滤
		if search != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(search)) {
			continue
		}

		// 应用分页
		if matched >= offset && len(lines) < limit {
			lines = append(lines, line)
		}
		matched++
	}

	return lines, total, reader.Err()
}

func (ws *WebServer) sendJSONResponse(w http.ResponseWriter, success bool, data interface{}, errorMsg string) {
	ws.sendJSONResponseWithStatus(w, http.StatusOK, success, data, errorMsg)
}

func (ws *WebServer) sendJSONResponseWithStatus(w http.ResponseWriter, statusCode int, success bool, data interface{}, errorMsg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)

	response := LogViewResponse{
		Success: success,
		Data:    data,
		Error:   errorMsg,
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("编码响应失败: %v", err)
	}
}

func (ws *WebServer) getLogFilesList() ([]FileInfo, error) {
	files, err := logzFileGlob(ws.logDir)
	if err != nil {
		return nil, err
	}
	var fileInfos []FileInfo
	for _, file := range files {
		stat, err := os.Stat(file)
		if err != nil {
			continue
		}
		fileInfos = append(fileInfos, FileInfo{
			Name:         filepath.Base(file),
			Size:         stat.Size(),
			ModTime:      stat.ModTime(),
			IsCompressed: strings.HasSuffix(file, ".gz"),
		})
	}
	return fileInfos, nil
}

func logzFileGlob(logDir string) ([]string, error) {
	var files []string
	for _, pattern := range []string{"*.log", "*.log.gz"} {
		matched, err := filepath.Glob(filepath.Join(logDir, pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, matched...)
	}
	return files, nil
}

// 中间件函数

func (ws *WebServer) authHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ws.token == "" {
			next(w, r)
			return
		}

		token := r.Header.Get("X-API-Token")
		if token == "" {
			auth := r.Header.Get("Authorization")
			if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
				token = strings.TrimSpace(auth[7:])
			}
		}

		if subtle.ConstantTimeCompare([]byte(token), []byte(ws.token)) != 1 {
			ws.sendJSONResponseWithStatus(w, http.StatusUnauthorized, false, nil, "未授权：请携带有效的 API Token")
			return
		}
		next(w, r)
	}
}

func (ws *WebServer) corsHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := false
		if origin != "" {
			if ws.allowedOrigins["*"] {
				w.Header().Set("Access-Control-Allow-Origin", "*")
				allowed = true
			} else if ws.allowedOrigins[origin] {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
				allowed = true
			}
		}

		if allowed {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Token")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}

		if r.Method == http.MethodOptions {
			if origin != "" && !allowed {
				ws.sendJSONResponseWithStatus(w, http.StatusForbidden, false, nil, "CORS origin not allowed")
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next(w, r)
	}
}

func (ws *WebServer) rateLimitHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 按主机限流，忽略每次连接变化的端口
		clientIP := r.RemoteAddr
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			clientIP = host
		}
		now := time.Now()
		cutoff := now.Add(-time.Minute)

		ws.rateMutex.Lock()
		// 定期清理过期记录，避免 map 无限增长
		if now.Sub(ws.rateLastCleanup) >= time.Minute {
			for ip, times := range ws.rateRequests {
				valid := times[:0]
				for _, t := range times {
					if t.After(cutoff) {
						valid = append(valid, t)
					}
				}
				if len(valid) == 0 {
					delete(ws.rateRequests, ip)
				} else {
					ws.rateRequests[ip] = valid
				}
			}
			ws.rateLastCleanup = now
		}

		times := ws.rateRequests[clientIP]
		valid := make([]time.Time, 0, len(times)+1)
		for _, t := range times {
			if t.After(cutoff) {
				valid = append(valid, t)
			}
		}

		if len(valid) >= 100 {
			ws.rateRequests[clientIP] = valid
			ws.rateMutex.Unlock()
			ws.sendJSONResponseWithStatus(w, http.StatusTooManyRequests, false, nil, "Rate limit exceeded")
			return
		}

		ws.rateRequests[clientIP] = append(valid, now)
		ws.rateMutex.Unlock()

		next(w, r)
	}
}

func (ws *WebServer) logHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// 创建响应记录器
		rec := &responseRecorder{ResponseWriter: w, statusCode: http.StatusOK}

		next(rec, r)

		// 记录请求日志
		duration := time.Since(start)
		log.Printf("%s %s %d %v %s", r.Method, r.URL.Path, rec.statusCode, duration, r.RemoteAddr)
	}
}

func (ws *WebServer) gzipHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gzWriter := gzip.NewWriter(w)
		defer gzWriter.Close()

		gzResponseWriter := &gzipResponseWriter{writer: gzWriter, ResponseWriter: w}
		next.ServeHTTP(gzResponseWriter, r)
	})
}

// 响应记录器
type responseRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (r *responseRecorder) WriteHeader(statusCode int) {
	r.statusCode = statusCode
	r.ResponseWriter.WriteHeader(statusCode)
}

func (r *responseRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Gzip响应写入器
type gzipResponseWriter struct {
	http.ResponseWriter
	writer *gzip.Writer
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	return w.writer.Write(b)
}

func (w *gzipResponseWriter) Header() http.Header {
	return w.ResponseWriter.Header()
}

// 缓存清理
func (ws *WebServer) cacheCleanup() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			ws.cacheMutex.Lock()
			now := time.Now()
			for key, entry := range ws.fileCache {
				if now.After(entry.expiry) {
					delete(ws.fileCache, key)
				}
			}
			ws.cacheMutex.Unlock()
		case <-ws.shutdownCh:
			return
		}
	}
}

// 处理日志流连接（SSE 心跳）
func (ws *WebServer) handleLogStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		ws.sendJSONResponseWithStatus(w, http.StatusInternalServerError, false, nil, "流式响应不受支持")
		return
	}

	// SSE 长连接不受 Server WriteTimeout 限制
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	fmt.Fprintf(w, "event: connected\ndata: {\"type\":\"connected\"}\n\n")
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			fmt.Fprintf(w, "event: heartbeat\ndata: {\"type\":\"heartbeat\",\"timestamp\":\"%s\"}\n\n", time.Now().Format(time.RFC3339))
			flusher.Flush()
		}
	}
}

// 处理文件上传
func (ws *WebServer) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		ws.sendJSONResponseWithStatus(w, http.StatusMethodNotAllowed, false, nil, "Method not allowed")
		return
	}

	// 限制上传总大小为 10MB
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)
	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		ws.sendJSONResponseWithStatus(w, http.StatusBadRequest, false, nil, "解析上传文件失败或文件过大")
		return
	}

	file, handler, err := r.FormFile("file")
	if err != nil {
		ws.sendJSONResponseWithStatus(w, http.StatusBadRequest, false, nil, "获取上传文件失败")
		return
	}
	defer file.Close()

	filename := filepath.Base(handler.Filename)
	if err := validateFilename(filename); err != nil {
		ws.sendJSONResponseWithStatus(w, http.StatusBadRequest, false, nil, "无效的文件名")
		return
	}
	if !strings.HasSuffix(filename, ".log") && !strings.HasSuffix(filename, ".log.gz") {
		ws.sendJSONResponseWithStatus(w, http.StatusBadRequest, false, nil, "只支持.log和.log.gz文件")
		return
	}

	dstPath, err := ws.safeJoin(filename)
	if err != nil {
		ws.sendJSONResponseWithStatus(w, http.StatusBadRequest, false, nil, "无效的文件名")
		return
	}

	// 不覆盖已有文件（尤其是正在写入的日志文件）
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		if os.IsExist(err) {
			ws.sendJSONResponseWithStatus(w, http.StatusConflict, false, nil, "文件已存在")
			return
		}
		ws.sendJSONResponseWithStatus(w, http.StatusInternalServerError, false, nil, "创建文件失败")
		return
	}

	if _, err := io.Copy(dst, file); err != nil {
		dst.Close()
		os.Remove(dstPath)
		ws.sendJSONResponseWithStatus(w, http.StatusInternalServerError, false, nil, "保存文件失败")
		return
	}
	if err := dst.Close(); err != nil {
		os.Remove(dstPath)
		ws.sendJSONResponseWithStatus(w, http.StatusInternalServerError, false, nil, "保存文件失败")
		return
	}

	ws.sendJSONResponse(w, true, map[string]string{"message": "文件上传成功"}, "")
}

// 优雅关闭
func (ws *WebServer) Shutdown(ctx context.Context) error {
	ws.shutdownOnce.Do(func() {
		close(ws.shutdownCh)
	})
	if ws.server == nil {
		return nil
	}
	return ws.server.Shutdown(ctx)
}

// parsePagination 解析并规范化 limit/offset 查询参数
func parsePagination(r *http.Request, defaultLimit int) (int, int) {
	if defaultLimit <= 0 {
		defaultLimit = 100
	}
	limit := defaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 10000 {
		limit = 10000
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	return limit, offset
}

func main() {
	logDir := "logs"
	port := "8080"

	// 从环境变量读取配置
	if envLogDir := os.Getenv("LOG_DIR"); envLogDir != "" {
		logDir = envLogDir
	}
	if envPort := os.Getenv("PORT"); envPort != "" {
		port = envPort
	}

	// 确保日志目录存在
	if err := os.MkdirAll(logDir, 0755); err != nil {
		fmt.Printf("创建日志目录失败: %v\n", err)
		return
	}

	server := NewWebServer(logDir, port)
	if err := server.Start(); err != nil {
		fmt.Printf("启动Web服务器失败: %v\n", err)
	}
}
