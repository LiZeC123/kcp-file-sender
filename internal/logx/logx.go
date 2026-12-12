// Package logx 提供服务端日志。日志写入当前目录下的 kfs.log，
// 每次启动以 O_TRUNC 打开，即完全清空重写。
package logx

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Logger 是并发安全的文件日志器。
type Logger struct {
	mu sync.Mutex
	f  *os.File
}

// New 打开（并截断）日志文件。
func New(path string) (*Logger, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	l := &Logger{f: f}
	l.Infof("==== 日志开始 ====")
	return l, nil
}

func (l *Logger) Infof(format string, args ...any)  { l.write("INFO", format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.write("WARN", format, args...) }
func (l *Logger) Errorf(format string, args ...any) { l.write("ERROR", format, args...) }

func (l *Logger) write(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("%s [%-5s] %s\n", time.Now().Format("2006-01-02 15:04:05.000"), level, msg)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	_, _ = l.f.WriteString(line)
}

// Close 关闭日志文件。
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
