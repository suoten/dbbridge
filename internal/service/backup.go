package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	types "dbbridge/pkg"
)

// BackupService 备份与回滚服务
type BackupService struct{}

// NewBackupService 创建备份服务
func NewBackupService() *BackupService {
	return &BackupService{}
}

// BackupTableItem 备份表信息（前端展示用）
type BackupTableItem struct {
	BackupName   string `json:"backupName"`
	OriginalName string `json:"originalName"`
}

// backupNameRe 备份表名格式: _bak_原表名_20260830_153022
var backupNameRe = regexp.MustCompile(`^_bak_(.+)_(\d{8}_\d{6}(?:_\d{9})?)$`)

// isValidBackupName 校验表名确实是本工具生成的备份表，防止恶意/误传表名
// 直接触发 DROP/RENAME（旧实现任意表名都会被执行，可删除生产库任意表）
func isValidBackupName(backupName string) bool {
	match := backupNameRe.FindStringSubmatch(backupName)
	if match == nil {
		return false
	}
	timestamp := match[2]
	layout := "20060102_150405"
	if len(timestamp) == len("20060102_150405_000000000") {
		timestamp = timestamp[:15] + "." + timestamp[16:]
		layout = "20060102_150405.000000000"
	}
	_, err := time.Parse(layout, timestamp)
	return err == nil
}

// ParseBackupName 从备份表名解析出原表名（正则匹配时间戳后缀，避免数下划线的歧义）
func ParseBackupName(backupName string) string {
	if m := backupNameRe.FindStringSubmatch(backupName); m != nil {
		return m[1]
	}
	return strings.TrimPrefix(backupName, "_bak_")
}

func newAdapter(config types.ConnectionConfig) (types.DatabaseAdapter, error) {
	adapter := types.NewAdapter(config.Type)
	if adapter == nil {
		return nil, fmt.Errorf("不支持的数据库类型: %s", config.Type)
	}
	return adapter, nil
}

// GetBackupTables 获取目标库中所有备份表（以 _bak_ 开头的表）
func (s *BackupService) GetBackupTables(ctx context.Context, config types.ConnectionConfig) (backups []BackupTableItem, retErr error) {
	adapter, err := newAdapter(config)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := adapter.Close(); closeErr != nil {
			closeErr = fmt.Errorf("关闭备份列表数据库连接失败: %w", closeErr)
			if retErr == nil {
				retErr = &types.BackupListWarning{Err: closeErr}
			} else {
				retErr = errors.Join(retErr, closeErr)
			}
		}
	}()

	if err := adapter.Connect(ctx, config); err != nil {
		return nil, err
	}

	allTables, err := adapter.GetTables(ctx)
	if err != nil {
		return nil, err
	}

	for _, t := range allTables {
		// 只展示符合当前/历史备份命名规范的对象，避免把普通业务表
		// 或不完整的 _bak_ 前缀对象误认为可恢复备份。
		if isValidBackupName(t.Name) {
			backups = append(backups, BackupTableItem{
				BackupName:   t.Name,
				OriginalName: ParseBackupName(t.Name),
			})
		}
	}
	return backups, nil
}

// RestoreTable 从备份恢复单张表（删除当前同名表，将备份表重命名回原表名）
func (s *BackupService) RestoreTable(ctx context.Context, config types.ConnectionConfig, backupName string) (originalName string, retErr error) {
	if !isValidBackupName(backupName) {
		return "", fmt.Errorf("非法的备份表名: %s（备份表名应形如 _bak_原表名_20260830_153022）", backupName)
	}
	adapter, err := newAdapter(config)
	if err != nil {
		return "", err
	}
	restoreCommitted := false
	defer func() {
		if closeErr := adapter.Close(); closeErr != nil {
			closeErr = fmt.Errorf("关闭恢复数据库连接失败: %w", closeErr)
			if restoreCommitted {
				retErr = &types.RestoreCommittedError{Err: errors.Join(retErr, closeErr)}
			} else {
				retErr = errors.Join(retErr, closeErr)
			}
		}
	}()

	if err := adapter.Connect(ctx, config); err != nil {
		return "", err
	}

	originalName = ParseBackupName(backupName)
	if err := adapter.RestoreFromBackup(ctx, backupName, originalName); err != nil {
		var committedErr *types.RestoreCommittedError
		if errors.As(err, &committedErr) {
			restoreCommitted = true
			return originalName, err
		}
		return "", err
	}
	restoreCommitted = true
	return originalName, nil
}

// RestoreResult 批量回滚结果
type RestoreResult struct {
	SuccessCount   int      `json:"successCount"`
	FailedCount    int      `json:"failedCount"`
	CancelledCount int      `json:"cancelledCount"`
	RestoredItems  []string `json:"restoredItems,omitempty"`
	FailedItems    []string `json:"failedItems,omitempty"`
	CancelledItems []string `json:"cancelledItems,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// RestoreAllTables 批量从备份恢复多张表
func (s *BackupService) RestoreAllTables(ctx context.Context, config types.ConnectionConfig, backupNames []string) (result RestoreResult) {
	if len(backupNames) == 0 {
		return result
	}

	// Classify malformed and duplicate input before considering cancellation,
	// so invalid requests are never reported as work that was merely skipped.
	duplicate := make([]bool, len(backupNames))
	seen := make(map[string]struct{}, len(backupNames))
	for i, name := range backupNames {
		if !isValidBackupName(name) {
			continue
		}
		if _, exists := seen[name]; exists {
			duplicate[i] = true
			continue
		}
		seen[name] = struct{}{}
	}
	markInvalid := func(name string, isDuplicate bool) {
		result.FailedCount++
		if isDuplicate {
			result.FailedItems = append(result.FailedItems, fmt.Sprintf("%s: 重复的备份表名，本次批量恢复不会重复执行", name))
			return
		}
		result.FailedItems = append(result.FailedItems, fmt.Sprintf("%s: 非法的备份表名", name))
	}
	markCancelled := func(names []string, start int) {
		for offset, name := range names {
			index := start + offset
			if !isValidBackupName(name) || duplicate[index] {
				markInvalid(name, duplicate[index])
				continue
			}
			result.CancelledCount++
			result.CancelledItems = append(result.CancelledItems, fmt.Sprintf("%s: %v", name, ctx.Err()))
		}
	}
	if ctx.Err() != nil {
		markCancelled(backupNames, 0)
		return result
	}

	adapter, err := newAdapter(config)
	if err != nil {
		for i, name := range backupNames {
			if !isValidBackupName(name) || duplicate[i] {
				markInvalid(name, duplicate[i])
				continue
			}
			result.FailedCount++
			result.FailedItems = append(result.FailedItems, fmt.Sprintf("%s: %v", name, err))
		}
		return result
	}
	defer func() {
		if closeErr := adapter.Close(); closeErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("关闭批量恢复数据库连接失败: %v", closeErr))
		}
	}()

	if err := adapter.Connect(ctx, config); err != nil {
		if ctx.Err() != nil {
			markCancelled(backupNames, 0)
		} else {
			for i, name := range backupNames {
				if !isValidBackupName(name) || duplicate[i] {
					markInvalid(name, duplicate[i])
					continue
				}
				result.FailedCount++
				result.FailedItems = append(result.FailedItems, fmt.Sprintf("%s: 连接数据库失败: %v", name, err))
			}
		}
		return result
	}

	for i, backupName := range backupNames {
		if !isValidBackupName(backupName) || duplicate[i] {
			markInvalid(backupName, duplicate[i])
			continue
		}
		if ctx.Err() != nil {
			markCancelled(backupNames[i:], i)
			break
		}

		originalName := ParseBackupName(backupName)
		if err := adapter.RestoreFromBackup(ctx, backupName, originalName); err != nil {
			var committedErr *types.RestoreCommittedError
			if errors.As(err, &committedErr) {
				// 数据已提交，必须计入成功并单独展示清理警告，不能误报为恢复失败。
				result.SuccessCount++
				result.RestoredItems = append(result.RestoredItems, originalName)
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", backupName, err))
				continue
			}
			result.FailedCount++
			// 当前项目已经进入适配器执行，错误结果不能伪装成“未执行”；
			// 仅将后续尚未启动的项目标记为取消。
			result.FailedItems = append(result.FailedItems, fmt.Sprintf("%s: %v", backupName, err))
			if ctx.Err() != nil {
				markCancelled(backupNames[i+1:], i+1)
				break
			}
		} else {
			result.SuccessCount++
			result.RestoredItems = append(result.RestoredItems, originalName)
		}
	}

	return result
}

// DeleteBackup 删除一个备份表（确认迁移无误后清理）
func (s *BackupService) DeleteBackup(ctx context.Context, config types.ConnectionConfig, backupName string) (retErr error) {
	if !isValidBackupName(backupName) {
		return fmt.Errorf("非法的备份表名: %s（备份表名应形如 _bak_原表名_20260830_153022）", backupName)
	}
	adapter, err := newAdapter(config)
	if err != nil {
		return err
	}
	deleted := false
	defer func() {
		if closeErr := adapter.Close(); closeErr != nil {
			closeErr = fmt.Errorf("关闭备份清理数据库连接失败: %w", closeErr)
			if deleted {
				retErr = &types.BackupDeletedError{Err: errors.Join(retErr, closeErr)}
			} else {
				retErr = errors.Join(retErr, closeErr)
			}
		}
	}()

	if err := adapter.Connect(ctx, config); err != nil {
		return err
	}
	if err := adapter.DropBackup(ctx, backupName); err != nil {
		return err
	}
	deleted = true
	return nil
}
