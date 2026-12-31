package migrationlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	types "dbbridge/pkg"
)

// 验证日志文件创建、写入与内容格式；writer 为 nil 时静默跳过不 panic
func TestWriterRoundTrip(t *testing.T) {
	w, err := NewWriter()
	if err != nil {
		t.Fatalf("NewWriter 失败: %v", err)
	}
	if w.Path() == "" {
		t.Fatal("日志文件路径不应为空")
	}
	if filepath.Base(w.Path()) == "logs" {
		t.Fatalf("路径应包含日志文件名: %s", w.Path())
	}

	// nil 安全：不应 panic
	var nilWriter *Writer
	nilWriter.Write(types.LogEntry{Level: "INFO", Message: "nil test"})

	w.Write(types.LogEntry{Time: "2026-09-20 14:51:12", Level: "INFO", Table: "ba_icd_jbbm", Message: "数据迁移完成"})
	w.Write(types.LogEntry{Time: "2026-09-20 14:51:12", Level: "ERROR", Message: "包含\n换行的错误详情"})

	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	// 重复 Close 应幂等
	if err := w.Close(); err != nil {
		t.Fatalf("重复 Close 应幂等: %v", err)
	}

	data, err := os.ReadFile(w.Path())
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "2026-09-20 14:51:12 [INFO] ba_icd_jbbm: 数据迁移完成") {
		t.Errorf("带表名的日志行格式不符:\n%s", content)
	}
	if !strings.Contains(content, "[ERROR] : 包含\n换行的错误详情") {
		t.Errorf("无表名/多行错误日志格式不符:\n%s", content)
	}
}

func TestWriterFilesAreUniqueAndPrivate(t *testing.T) {
	first, err := NewWriter()
	if err != nil {
		t.Fatalf("创建第一个日志文件失败: %v", err)
	}
	defer first.Close()

	second, err := NewWriter()
	if err != nil {
		t.Fatalf("创建第二个日志文件失败: %v", err)
	}
	defer second.Close()

	if first.Path() == second.Path() {
		t.Fatalf("并发迁移日志不应复用同一路径: %s", first.Path())
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(first.Path())
		if err != nil {
			t.Fatalf("读取日志文件权限失败: %v", err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Errorf("日志文件权限过宽: %o，期望仅所有者可访问", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(filepath.Dir(first.Path()))
		if err != nil {
			t.Fatalf("读取日志目录权限失败: %v", err)
		}
		if dirInfo.Mode().Perm()&0077 != 0 {
			t.Errorf("日志目录权限过宽: %o，期望仅所有者可访问", dirInfo.Mode().Perm())
		}
	}
}

func TestWriterConcurrentWriteAndClose(t *testing.T) {
	w, err := NewWriter()
	if err != nil {
		t.Fatalf("NewWriter 失败: %v", err)
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				w.Write(types.LogEntry{
					Level:   "INFO",
					Table:   "concurrent",
					Message: fmt.Sprintf("worker=%d entry=%d", worker, i),
				})
			}
		}(worker)
	}
	go func() {
		_ = w.Close()
	}()
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("重复 Close 失败: %v", err)
	}
}


func TestWriterCloseReturnsPreviouslyObservedWriteFailure(t *testing.T) {
	w, err := NewWriter()
	if err != nil {
		t.Fatalf("NewWriter 失败: %v", err)
	}
	writeErr := errors.New("simulated disk write failure")
	w.mu.Lock()
	w.writeErr = fmt.Errorf("写入迁移日志失败: %w", writeErr)
	w.mu.Unlock()

	if err := w.Close(); !errors.Is(err, writeErr) {
		t.Fatalf("Close() error = %v, want wrapped write failure", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("重复 Close() 应幂等，got %v", err)
	}
}
