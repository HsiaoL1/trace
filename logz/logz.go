package logz

import (
	"context"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HsiaoL1/trace"
	"github.com/sirupsen/logrus"
)

// Logger 日志器接口
type Logger interface {
	Debug(args ...any)
	Debugf(format string, args ...any)
	Info(args ...any)
	Infof(format string, args ...any)
	Warn(args ...any)
	Warnf(format string, args ...any)
	Error(args ...any)
	Errorf(format string, args ...any)
	Fatal(args ...any)
	Fatalf(format string, args ...any)
	Panic(args ...any)
	Panicf(format string, args ...any)
	WithField(key string, value any) *logrus.Entry
	WithFields(fields logrus.Fields) *logrus.Entry
	WithError(err error) *logrus.Entry
}

// DefaultLogger 默认日志器实现
type DefaultLogger struct {
	logrus      *logrus.Logger
	mutex       sync.RWMutex
	config      *LoggerConfig
	ownedCloser io.Closer // 当前由日志器自己打开、需要关闭的文件/轮转写入器
}

// LoggerConfig 日志器配置
type LoggerConfig struct {
	Level          string
	Format         string
	Output         io.Writer
	FilePath       string
	EnableCaller   bool
	EmailConfig    *EmailConfig
	RotationConfig *RotationConfig
}

// EmailConfig 邮件配置
type EmailConfig struct {
	Enabled  bool
	ToEmail  string
	OnLevels []string      // 哪些级别发送邮件
	Throttle time.Duration // 邮件限流
	lastSent time.Time
	mutex    sync.Mutex
}

// RotationConfig 轮转配置
type RotationConfig struct {
	MaxSize    int64
	MaxBackups int
	Enabled    bool
}

// 全局默认日志器
var defaultLogger *DefaultLogger
var loggerMutex sync.RWMutex

// 兼容性全局变量
var Logrus *logrus.Logger

// 日志级别常量
const (
	LevelDebug = "debug"
	LevelInfo  = "info"
	LevelWarn  = "warn"
	LevelError = "error"
	LevelFatal = "fatal"
	LevelPanic = "panic"
)

// 日志格式常量
const (
	FormatText = "text"
	FormatJSON = "json"
)

// 初始化函数
func init() {
	level := strings.ToLower(strings.TrimSpace(os.Getenv("TRACE_LOG_LEVEL")))
	if level == "" {
		level = LevelInfo
	}
	logFile := os.Getenv("TRACE_LOG_FILE")

	// 初始化默认日志器
	defaultConfig := &LoggerConfig{
		Level:        level,
		Format:       FormatText,
		Output:       os.Stdout,
		FilePath:     logFile,
		EnableCaller: false,
	}
	defaultLogger = NewDefaultLogger(defaultConfig)

	// 兼容性设置
	Logrus = defaultLogger.logrus
}

// NewDefaultLogger 创建默认日志器
func NewDefaultLogger(config *LoggerConfig) *DefaultLogger {
	if config == nil {
		config = &LoggerConfig{
			Level:        LevelInfo,
			Format:       FormatText,
			Output:       os.Stdout,
			EnableCaller: false,
		}
	}
	if config.Output == nil {
		config.Output = os.Stdout
	}

	logger := &DefaultLogger{
		logrus: logrus.New(),
		config: config,
	}

	logger.applyConfig()
	return logger
}

// applyConfig 应用配置
func (l *DefaultLogger) applyConfig() {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	l.setLevelLocked(l.config.Level)
	l.setFormatLocked(l.config.Format)
	output := l.config.Output
	if output == nil {
		output = os.Stdout
	}
	l.logrus.SetOutput(output)
	l.config.Output = output
	l.logrus.SetReportCaller(l.config.EnableCaller)

	if l.config.FilePath != "" {
		if l.config.RotationConfig != nil && l.config.RotationConfig.Enabled {
			_ = l.setFileOutputWithRotationLocked(l.config.FilePath, l.config.RotationConfig.MaxSize, l.config.RotationConfig.MaxBackups)
		} else {
			_ = l.setFileOutputLocked(l.config.FilePath)
		}
	}
}

// GetDefaultLogger 获取默认日志器
func GetDefaultLogger() *DefaultLogger {
	loggerMutex.RLock()
	defer loggerMutex.RUnlock()
	return defaultLogger
}

// SetDefaultLogger 设置默认日志器
func SetDefaultLogger(logger *DefaultLogger) {
	if logger == nil {
		return
	}
	loggerMutex.Lock()
	old := defaultLogger
	defaultLogger = logger
	Logrus = logger.logrus // 更新兼容性变量
	loggerMutex.Unlock()

	// 如果已经初始化了聚合器，为新日志器补挂聚合 Hook
	if old != logger {
		if aggregator := GetGlobalAggregator(); aggregator != nil {
			logger.logrus.AddHook(NewAggregatorHook(aggregator, aggregator.serviceName))
		}
	}
}

// setLevelLocked 设置日志级别（调用方需持有 mutex）
func (l *DefaultLogger) setLevelLocked(level string) {
	switch strings.ToLower(level) {
	case LevelDebug:
		l.logrus.SetLevel(logrus.DebugLevel)
	case LevelInfo:
		l.logrus.SetLevel(logrus.InfoLevel)
	case LevelWarn:
		l.logrus.SetLevel(logrus.WarnLevel)
	case LevelError:
		l.logrus.SetLevel(logrus.ErrorLevel)
	case LevelFatal:
		l.logrus.SetLevel(logrus.FatalLevel)
	case LevelPanic:
		l.logrus.SetLevel(logrus.PanicLevel)
	default:
		l.logrus.SetLevel(logrus.InfoLevel)
	}
	l.config.Level = strings.ToLower(level)
}

// setLevel 设置日志级别（内部方法，线程安全）
func (l *DefaultLogger) setLevel(level string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.setLevelLocked(level)
}

// SetLevel 设置日志级别（全局函数，兼容性）
func SetLevel(level string) {
	GetDefaultLogger().setLevel(level)
}

// setFormatLocked 设置日志格式（调用方需持有 mutex）
func (l *DefaultLogger) setFormatLocked(format string) {
	callerPrettyfier := func(f *runtime.Frame) (string, string) {
		filename := filepath.Base(f.File)
		return "", fmt.Sprintf("%s:%d", filename, f.Line)
	}

	switch strings.ToLower(format) {
	case FormatJSON:
		l.logrus.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat:  time.RFC3339,
			CallerPrettyfier: callerPrettyfier,
		})
	case FormatText:
		fallthrough
	default:
		l.logrus.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:    true,
			TimestampFormat:  time.RFC3339,
			CallerPrettyfier: callerPrettyfier,
		})
	}
	l.config.Format = format
}

// setFormat 设置日志格式（内部方法，线程安全）
func (l *DefaultLogger) setFormat(format string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.setFormatLocked(format)
}

// SetFormat 设置日志格式（全局函数，兼容性）
func SetFormat(format string) {
	GetDefaultLogger().setFormat(format)
}

// closeOwnedLocked 关闭日志器自己打开的输出（调用方需持有 mutex）
func (l *DefaultLogger) closeOwnedLocked() error {
	if l.ownedCloser == nil {
		return nil
	}
	err := l.ownedCloser.Close()
	l.ownedCloser = nil
	return err
}

// SetOutput 设置日志输出位置（线程安全）
func (l *DefaultLogger) SetOutput(output io.Writer) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if output == nil {
		output = os.Stdout
	}
	_ = l.closeOwnedLocked()
	l.logrus.SetOutput(output)
	l.config.Output = output
}

// SetOutput 设置日志输出位置（全局函数，兼容性）
func SetOutput(output io.Writer) {
	GetDefaultLogger().SetOutput(output)
}

// setFileOutputLocked 设置日志文件输出（调用方需持有 mutex）
func (l *DefaultLogger) setFileOutputLocked(filePath string) error {
	if filePath == "" {
		return fmt.Errorf("文件路径不能为空")
	}

	// 确保目录存在
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建日志目录失败: %w", err)
	}

	// 打开或创建日志文件
	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("打开日志文件失败: %w", err)
	}

	// 先切换输出再关闭旧句柄，避免打开失败时丢失输出
	old := l.ownedCloser
	l.ownedCloser = file
	l.logrus.SetOutput(file)
	l.config.Output = file
	l.config.FilePath = filePath
	l.config.RotationConfig = nil
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// setFileOutput 设置日志文件输出（内部方法）
func (l *DefaultLogger) setFileOutput(filePath string) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.setFileOutputLocked(filePath)
}

// SetFileOutput 设置日志文件输出（全局函数，兼容性）
func SetFileOutput(filePath string) error {
	return GetDefaultLogger().setFileOutput(filePath)
}

// setFileOutputWithRotationLocked 设置带轮转的日志文件输出（调用方需持有 mutex）
func (l *DefaultLogger) setFileOutputWithRotationLocked(filePath string, maxSize int64, maxBackups int) error {
	if maxSize <= 0 {
		maxSize = 100 * 1024 * 1024 // 100MB
	}
	if maxBackups <= 0 {
		maxBackups = 3
	}

	writer, err := newRotatingFileWriter(filePath, maxSize, maxBackups)
	if err != nil {
		return err
	}

	old := l.ownedCloser
	l.ownedCloser = writer
	l.logrus.SetOutput(writer)
	l.config.Output = writer
	l.config.FilePath = filePath
	l.config.RotationConfig = &RotationConfig{
		MaxSize:    maxSize,
		MaxBackups: maxBackups,
		Enabled:    true,
	}
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// SetFileOutputWithRotation 设置日志文件输出（带按大小轮转）
func SetFileOutputWithRotation(filePath string, maxSize int64, maxBackups int) error {
	logger := GetDefaultLogger()
	logger.mutex.Lock()
	defer logger.mutex.Unlock()
	return logger.setFileOutputWithRotationLocked(filePath, maxSize, maxBackups)
}

// EnableCaller 启用调用者信息（线程安全）
func (l *DefaultLogger) EnableCaller() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.logrus.SetReportCaller(true)
	l.config.EnableCaller = true
}

// DisableCaller 禁用调用者信息（线程安全）
func (l *DefaultLogger) DisableCaller() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.logrus.SetReportCaller(false)
	l.config.EnableCaller = false
}

// EnableCaller 启用调用者信息（全局函数，兼容性）
func EnableCaller() {
	GetDefaultLogger().EnableCaller()
}

// DisableCaller 禁用调用者信息（全局函数，兼容性）
func DisableCaller() {
	GetDefaultLogger().DisableCaller()
}

// EmailNotifier 邮件通知器
type EmailNotifier struct {
	config   *EmailConfig
	throttle map[string]time.Time
	mutex    sync.Mutex
}

// NewEmailNotifier 创建邮件通知器
func NewEmailNotifier(config *EmailConfig) *EmailNotifier {
	if config == nil {
		config = &EmailConfig{
			Enabled:  false,
			Throttle: 5 * time.Minute,
		}
	}

	return &EmailNotifier{
		config:   config,
		throttle: make(map[string]time.Time),
	}
}

// shouldSendEmail 检查是否应该发送邮件
func (n *EmailNotifier) shouldSendEmail(level string) bool {
	if !n.config.Enabled || n.config.ToEmail == "" {
		return false
	}

	// 检查级别是否在允许列表中
	if len(n.config.OnLevels) > 0 {
		found := false
		for _, allowedLevel := range n.config.OnLevels {
			if strings.EqualFold(allowedLevel, level) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	// 检查限流
	n.mutex.Lock()
	defer n.mutex.Unlock()

	lastSent, exists := n.throttle[level]
	if exists && time.Since(lastSent) < n.config.Throttle {
		return false
	}

	n.throttle[level] = time.Now()
	return true
}

// sendEmailFunc 可替换的邮件发送函数，便于测试
var sendEmailFunc = trace.SendEmail

// sendEmailWithTimeout 带超时地发送邮件，避免阻塞日志或退出流程
func sendEmailWithTimeout(to, subject, body string, timeout time.Duration) error {
	send := sendEmailFunc
	done := make(chan error, 1)
	go func() {
		done <- send(to, subject, body)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("发送邮件超时")
	}
}

// findExternalCaller 查找日志库外部的调用位置，跳过 logz 内部栈帧
func findExternalCaller() string {
	pcs := make([]uintptr, 16)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if !strings.Contains(frame.Function, "github.com/HsiaoL1/trace/logz.") {
			return fmt.Sprintf("调用位置: %s:%d (%s)", filepath.Base(frame.File), frame.Line, frame.Function)
		}
		if !more {
			break
		}
	}
	return ""
}

// sendEmailNotification 发送邮件通知
func (n *EmailNotifier) sendEmailNotification(_ context.Context, level, message string) {
	if !n.shouldSendEmail(level) {
		return
	}

	callerInfo := findExternalCaller()

	// 构建邮件内容（对消息做 HTML 转义，避免标签注入）
	now := time.Now()
	subject := fmt.Sprintf("[%s] 系统日志告警 - %s", strings.ToUpper(level), now.Format("2006-01-02 15:04:05"))

	body := fmt.Sprintf(`
		<h2>系统日志告警</h2>
		<p><strong>级别:</strong> %s</p>
		<p><strong>时间:</strong> %s</p>
		<p><strong>消息:</strong> %s</p>
		<p><strong>%s</strong></p>
		<hr>
		<p><em>此邮件由系统自动发送，请及时处理。</em></p>
	`, html.EscapeString(strings.ToUpper(level)), now.Format("2006-01-02 15:04:05"), html.EscapeString(message), html.EscapeString(callerInfo))

	// 异步发送邮件，避免阻塞日志记录
	go func() {
		if err := sendEmailWithTimeout(n.config.ToEmail, subject, body, 15*time.Second); err != nil {
			// 避免循环调用，使用简单的输出
			fmt.Fprintf(os.Stderr, "[邮件通知失败] %v\n", err)
		}
	}()
}

// 全局邮件通知器
var globalEmailNotifier *EmailNotifier
var emailMutex sync.RWMutex

// loadEmailConfigFromEnv 从环境变量加载邮件配置
func loadEmailConfigFromEnv() *EmailConfig {
	toEmail := os.Getenv("TRACE_EMAIL_TO")
	if toEmail == "" {
		toEmail = os.Getenv("NOTIFICATION_EMAIL")
	}
	if toEmail == "" {
		toEmail = trace.GetDefaultNotifyEmail()
	}

	enabled := false
	if raw := os.Getenv("TRACE_EMAIL_ENABLED"); raw != "" {
		if parsed, err := strconv.ParseBool(raw); err == nil {
			enabled = parsed
		}
	} else if toEmail != "" {
		// 配置了收件人但未显式开关时默认启用
		enabled = true
	}

	return &EmailConfig{
		Enabled:  enabled,
		ToEmail:  toEmail,
		OnLevels: []string{"error", "fatal", "panic"},
		Throttle: 5 * time.Minute,
	}
}

// setLoggerEmailConfig 更新默认日志器中的邮件配置
func setLoggerEmailConfig(config *EmailConfig) {
	logger := GetDefaultLogger()
	logger.mutex.Lock()
	logger.config.EmailConfig = config
	logger.mutex.Unlock()
}

// SetEmailConfig 设置邮件配置
func SetEmailConfig(config *EmailConfig) {
	emailMutex.Lock()
	defer emailMutex.Unlock()

	if config == nil {
		config = loadEmailConfigFromEnv()
	}

	globalEmailNotifier = NewEmailNotifier(config)
	setLoggerEmailConfig(config)
}

// getEmailNotifier 获取邮件通知器
func getEmailNotifier() *EmailNotifier {
	emailMutex.RLock()
	notifier := globalEmailNotifier
	emailMutex.RUnlock()

	if notifier != nil {
		return notifier
	}

	// 先释放读锁再获取写锁，避免 RWMutex 重入导致死锁
	emailMutex.Lock()
	defer emailMutex.Unlock()
	if globalEmailNotifier == nil {
		config := loadEmailConfigFromEnv()
		globalEmailNotifier = NewEmailNotifier(config)
		setLoggerEmailConfig(config)
	}
	return globalEmailNotifier
}

// sendEmailNotification 发送邮件通知（兼容性函数）
func sendEmailNotification(level, message string) {
	notifier := getEmailNotifier()
	if notifier != nil {
		notifier.sendEmailNotification(context.Background(), level, message)
	}
}

// sendEmailNotificationWithFormat 发送邮件通知（带格式化，兼容性函数）
func sendEmailNotificationWithFormat(level, format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	sendEmailNotification(level, message)
}

// 实现Logger接口
func (l *DefaultLogger) Debug(args ...any) {
	l.logrus.Debug(args...)
}

func (l *DefaultLogger) Debugf(format string, args ...any) {
	l.logrus.Debugf(format, args...)
}

func (l *DefaultLogger) Info(args ...any) {
	l.logrus.Info(args...)
}

func (l *DefaultLogger) Infof(format string, args ...any) {
	l.logrus.Infof(format, args...)
}

func (l *DefaultLogger) Warn(args ...any) {
	l.logrus.Warn(args...)
}

func (l *DefaultLogger) Warnf(format string, args ...any) {
	l.logrus.Warnf(format, args...)
}

func (l *DefaultLogger) Error(args ...any) {
	l.logrus.Error(args...)
}

func (l *DefaultLogger) Errorf(format string, args ...any) {
	l.logrus.Errorf(format, args...)
}

func (l *DefaultLogger) Fatal(args ...any) {
	l.logrus.Fatal(args...)
}

func (l *DefaultLogger) Fatalf(format string, args ...any) {
	l.logrus.Fatalf(format, args...)
}

func (l *DefaultLogger) Panic(args ...any) {
	l.logrus.Panic(args...)
}

func (l *DefaultLogger) Panicf(format string, args ...any) {
	l.logrus.Panicf(format, args...)
}

func (l *DefaultLogger) WithField(key string, value any) *logrus.Entry {
	return l.logrus.WithField(key, value)
}

func (l *DefaultLogger) WithFields(fields logrus.Fields) *logrus.Entry {
	return l.logrus.WithFields(fields)
}

func (l *DefaultLogger) WithError(err error) *logrus.Entry {
	return l.logrus.WithError(err)
}

// 全局日志方法（兼容性）

// Debug 调试日志
func Debug(args ...any) {
	GetDefaultLogger().Debug(args...)
}

// Debugf 格式化调试日志
func Debugf(format string, args ...any) {
	GetDefaultLogger().Debugf(format, args...)
}

// Info 信息日志
func Info(args ...any) {
	GetDefaultLogger().Info(args...)
}

// Infof 格式化信息日志
func Infof(format string, args ...any) {
	GetDefaultLogger().Infof(format, args...)
}

// Warn 警告日志
func Warn(args ...any) {
	GetDefaultLogger().Warn(args...)
}

// Warnf 格式化警告日志
func Warnf(format string, args ...any) {
	GetDefaultLogger().Warnf(format, args...)
}

// Error 错误日志
func Error(args ...any) {
	GetDefaultLogger().Error(args...)
}

// ErrorWithEmail 错误日志（带邮件通知）
func ErrorWithEmail(sendEmail bool, args ...any) {
	GetDefaultLogger().Error(args...)
	if sendEmail {
		message := fmt.Sprint(args...)
		sendEmailNotification("error", message)
	}
}

// Errorf 格式化错误日志
func Errorf(format string, args ...any) {
	GetDefaultLogger().Errorf(format, args...)
}

// ErrorfWithEmail 格式化错误日志（带邮件通知）
func ErrorfWithEmail(sendEmail bool, format string, args ...any) {
	GetDefaultLogger().Errorf(format, args...)
	if sendEmail {
		sendEmailNotificationWithFormat("error", format, args...)
	}
}

// sendAlertEmailWithTimeout 同步发送致命/恐慌告警邮件，带超时保护
func sendAlertEmailWithTimeout(level, title, message string) {
	notifier := getEmailNotifier()
	if notifier == nil || !notifier.shouldSendEmail(level) {
		return
	}
	subject := fmt.Sprintf("[%s] %s - %s", strings.ToUpper(level), title, time.Now().Format("2006-01-02 15:04:05"))
	body := fmt.Sprintf("<h2>%s</h2><p>%s</p>", html.EscapeString(title), html.EscapeString(message))
	if err := sendEmailWithTimeout(notifier.config.ToEmail, subject, body, 10*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "[邮件通知失败] %v\n", err)
	}
}

// Fatal 致命错误日志（会调用os.Exit(1)）
func Fatal(args ...any) {
	GetDefaultLogger().Fatal(args...)
}

// FatalWithEmail 致命错误日志（带邮件通知，会调用os.Exit(1)）
func FatalWithEmail(sendEmail bool, args ...any) {
	if sendEmail {
		sendAlertEmailWithTimeout("fatal", "系统致命错误", fmt.Sprint(args...))
	}
	GetDefaultLogger().Fatal(args...)
}

// Fatalf 格式化致命错误日志
func Fatalf(format string, args ...any) {
	GetDefaultLogger().Fatalf(format, args...)
}

// FatalfWithEmail 格式化致命错误日志（带邮件通知）
func FatalfWithEmail(sendEmail bool, format string, args ...any) {
	if sendEmail {
		sendAlertEmailWithTimeout("fatal", "系统致命错误", fmt.Sprintf(format, args...))
	}
	GetDefaultLogger().Fatalf(format, args...)
}

// Panic 恐慌日志（会调用panic）
func Panic(args ...any) {
	GetDefaultLogger().Panic(args...)
}

// PanicWithEmail 恐慌日志（带邮件通知，会调用panic）
func PanicWithEmail(sendEmail bool, args ...any) {
	if sendEmail {
		sendAlertEmailWithTimeout("panic", "系统恐慌", fmt.Sprint(args...))
	}
	GetDefaultLogger().Panic(args...)
}

// Panicf 格式化恐慌日志
func Panicf(format string, args ...any) {
	GetDefaultLogger().Panicf(format, args...)
}

// PanicfWithEmail 格式化恐慌日志（带邮件通知）
func PanicfWithEmail(sendEmail bool, format string, args ...any) {
	if sendEmail {
		sendAlertEmailWithTimeout("panic", "系统恐慌", fmt.Sprintf(format, args...))
	}
	GetDefaultLogger().Panicf(format, args...)
}

// WithField 添加字段
func WithField(key string, value any) *logrus.Entry {
	return GetDefaultLogger().WithField(key, value)
}

// WithFields 添加多个字段
func WithFields(fields logrus.Fields) *logrus.Entry {
	return GetDefaultLogger().WithFields(fields)
}

// WithError 添加错误字段
func WithError(err error) *logrus.Entry {
	return GetDefaultLogger().WithError(err)
}

// 带追踪上下文的日志方法

// createTraceFields 创建追踪字段
func createTraceFields(traceID, spanID string) logrus.Fields {
	fields := logrus.Fields{}
	if traceID != "" {
		fields["trace_id"] = traceID
	}
	if spanID != "" {
		fields["span_id"] = spanID
	}
	return fields
}

// DebugWithTrace 带追踪上下文的调试日志
func DebugWithTrace(traceID, spanID string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Debug(args...)
}

// DebugfWithTrace 带追踪上下文的格式化调试日志
func DebugfWithTrace(traceID, spanID, format string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Debugf(format, args...)
}

// InfoWithTrace 带追踪上下文的信息日志
func InfoWithTrace(traceID, spanID string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Info(args...)
}

// InfofWithTrace 带追踪上下文的格式化信息日志
func InfofWithTrace(traceID, spanID, format string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Infof(format, args...)
}

// ErrorWithTrace 带追踪上下文的错误日志
func ErrorWithTrace(traceID, spanID string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Error(args...)
}

// ErrorWithTraceAndEmail 带追踪上下文的错误日志（带邮件通知）
func ErrorWithTraceAndEmail(traceID, spanID string, sendEmail bool, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Error(args...)
	if sendEmail {
		message := fmt.Sprint(args...)
		sendEmailNotification("error", message)
	}
}

// ErrorfWithTrace 带追踪上下文的格式化错误日志
func ErrorfWithTrace(traceID, spanID, format string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Errorf(format, args...)
}

// ErrorfWithTraceAndEmail 带追踪上下文的格式化错误日志（带邮件通知）
func ErrorfWithTraceAndEmail(traceID, spanID string, sendEmail bool, format string, args ...any) {
	GetDefaultLogger().WithFields(createTraceFields(traceID, spanID)).Errorf(format, args...)
	if sendEmail {
		sendEmailNotificationWithFormat("error", format, args...)
	}
}

// 便捷的初始化方法

// InitDefault 初始化默认配置
func InitDefault() {
	SetLevel(LevelInfo)
	SetFormat(FormatText)
	SetOutput(os.Stdout)
	EnableCaller()
}

// InitProduction 初始化生产环境配置
func InitProduction(logFile string) error {
	SetLevel(LevelInfo)
	SetFormat(FormatJSON)
	EnableCaller()

	if logFile != "" {
		return SetFileOutput(logFile)
	}
	return nil
}

// InitDevelopment 初始化开发环境配置
func InitDevelopment() {
	SetLevel(LevelDebug)
	SetFormat(FormatText)
	SetOutput(os.Stdout)
	EnableCaller()
}

// 日志聚合相关方法

// InitWithAggregation 初始化带聚合功能的日志系统
func InitWithAggregation(logFile, aggregateDir, serviceName string, rotationSize int64, maxBackups int) error {
	// 初始化基本配置
	SetLevel(LevelInfo)
	SetFormat(FormatJSON)
	EnableCaller()

	// 设置文件输出
	if logFile != "" {
		if err := SetFileOutput(logFile); err != nil {
			return err
		}
	}

	// 创建聚合器
	aggregator, err := NewLogAggregator(aggregateDir, serviceName, rotationSize, maxBackups)
	if err != nil {
		return err
	}

	// 设置全局聚合器
	SetGlobalAggregator(aggregator)

	// 添加聚合Hook
	hook := NewAggregatorHook(aggregator, serviceName)
	GetDefaultLogger().logrus.AddHook(hook)

	return nil
}

// QueryLogsByTraceID 根据TraceID查询日志
func QueryLogsByTraceID(traceID, logDir string, limit, offset int) (*LogQueryResult, error) {
	query := LogQuery{
		TraceID:  traceID,
		Limit:    limit,
		Offset:   offset,
		UseIndex: true, // 启用索引
	}
	return QueryLogs(query, logDir)
}

// QueryLogsBySpanID 根据SpanID查询日志
func QueryLogsBySpanID(spanID, logDir string, limit, offset int) (*LogQueryResult, error) {
	query := LogQuery{
		SpanID:   spanID,
		Limit:    limit,
		Offset:   offset,
		UseIndex: true, // 启用索引
	}
	return QueryLogs(query, logDir)
}

// QueryLogsByTimeRange 根据时间范围查询日志
func QueryLogsByTimeRange(startTime, endTime time.Time, logDir string, limit, offset int) (*LogQueryResult, error) {
	query := LogQuery{
		StartTime: startTime,
		EndTime:   endTime,
		Limit:     limit,
		Offset:    offset,
		UseIndex:  false, // 时间范围查询不使用索引
	}
	return QueryLogs(query, logDir)
}

// QueryLogsByLevel 根据日志级别查询
func QueryLogsByLevel(level, logDir string, limit, offset int) (*LogQueryResult, error) {
	query := LogQuery{
		Level:    level,
		Limit:    limit,
		Offset:   offset,
		UseIndex: true, // 启用索引
	}
	return QueryLogs(query, logDir)
}

// QueryLogsByService 根据服务名查询日志
func QueryLogsByService(service, logDir string, limit, offset int) (*LogQueryResult, error) {
	query := LogQuery{
		Service:  service,
		Limit:    limit,
		Offset:   offset,
		UseIndex: true, // 启用索引
	}
	return QueryLogs(query, logDir)
}

// QueryLogsByMessage 根据消息内容查询日志（支持正则表达式）
func QueryLogsByMessage(message, logDir string, limit, offset int) (*LogQueryResult, error) {
	query := LogQuery{
		Message:  message,
		Limit:    limit,
		Offset:   offset,
		UseIndex: false, // 消息内容查询不使用索引
	}
	return QueryLogs(query, logDir)
}

// QueryLogsWithIndex 使用索引的复杂查询
func QueryLogsWithIndex(query LogQuery, logDir string) (*LogQueryResult, error) {
	query.UseIndex = true
	return QueryLogs(query, logDir)
}

// QueryLogsWithoutIndex 不使用索引的查询（强制文件扫描）
func QueryLogsWithoutIndex(query LogQuery, logDir string) (*LogQueryResult, error) {
	query.UseIndex = false
	return QueryLogs(query, logDir)
}

// CleanupOldLogsDefault 清理一周前的日志文件
func CleanupOldLogsDefault(logDir string) error {
	return CleanupOldLogs(logDir, 7)
}

// GetLogStatsDefault 获取日志统计信息
func GetLogStatsDefault(logDir string) (map[string]any, error) {
	return GetLogStats(logDir)
}

// CloseAggregator 关闭全局聚合器
func CloseAggregator() error {
	aggregator := GetGlobalAggregator()
	if aggregator != nil {
		return aggregator.Close()
	}
	return nil
}

// Close 关闭默认日志器
func Close() error {
	// 关闭聚合器
	if err := CloseAggregator(); err != nil {
		return err
	}

	// 只关闭日志器自己打开的文件/轮转写入器，避免误关 os.Stdout
	logger := GetDefaultLogger()
	logger.mutex.Lock()
	defer logger.mutex.Unlock()
	return logger.closeOwnedLocked()
}
