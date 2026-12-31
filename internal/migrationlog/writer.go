// Package migrationlog 提供迁移日志的本地文件落盘能力。
//
// 迁移日志在前端界面受屏幕空间限制（长错误信息需要悬停才能看全），
// 失败场景不便查看与复制。本包把每次迁移的完整日志（含失败详情）
// 同步写入用户数据目录下的日志文件，便于事后排查、复制与归档。
package migrationlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	types "dbbridge/pkg"
)

// Writer 并发安全的迁移日志文件写入器
type Writer struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	writeErr error
}

// NewWriter 在用户数据目录 %AppData%/DBBridge/logs/ 下创建本次迁移的日志文件。
// 文件名包含时间戳与唯一后缀，避免并发进程覆盖日志。创建失败返回错误（调用方降级为
// 仅界面日志，不阻塞迁移）。
func NewWriter() (*Writer, error) {
	dataDir, err := os.UserConfigDir()
	if err != nil {
		dataDir = os.TempDir()
	}
	logDir := filepath.Join(dataDir, "DBBridge", "logs")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return nil, fmt.Errorf("创建日志目录失败: %w", err)
	}
	if err := os.Chmod(logDir, 0700); err != nil {
		return nil, fmt.Errorf("设置日志目录权限失败: %w", err)
	}
	pattern := fmt.Sprintf("migration_%s_*.log", time.Now().Format("20060102_150405"))
	f, err := os.CreateTemp(logDir, pattern)
	if err != nil {
		return nil, fmt.Errorf("创建日志文件失败: %w", err)
	}
	return &Writer{file: f, path: f.Name()}, nil
}

// Write 追加一条日志（线程安全；writer 为 nil 时静默跳过，方便调用方省判空）
func (w *Writer) Write(entry types.LogEntry) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return
	}
	if _, err := fmt.Fprintf(w.file, "%s [%s] %s: %s\n", entry.Time, entry.Level, entry.Table, entry.Message); err != nil {
		w.writeErr = errors.Join(w.writeErr, fmt.Errorf("写入迁移日志失败: %w", err))
	}
}

// Path 返回日志文件完整路径
func (w *Writer) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// Close 关闭日志文件
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	closeErr := w.file.Close()
	w.file = nil
	return errors.Join(w.writeErr, closeErr)
}
