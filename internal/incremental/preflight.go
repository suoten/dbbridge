// Package incremental - preflight.go 增量同步预检：发起同步前探测每张表
// 的增量能力并给出推荐，避免用户配置踩坑（指定不适合的增量列、对无法
// 增量的表抱有预期等——雷诺实测场景）。
package incremental

import (
	"context"
	"errors"
	"fmt"

	types "dbbridge/pkg"
)

// PreflightTables 探测一批表的增量能力（只读，不做任何同步动作）。
// source 必须已连接；config 用于解析按表增量列覆盖与目标表名映射。
// 单表探测失败不影响其他表（该表标记为 unsupported 并附原因）。
func PreflightTables(ctx context.Context, source types.DatabaseAdapter, config types.MigrationConfig, tables []string) []types.TablePreflight {
	// 构造轻量 Syncer 复用 pickIncrementColumn（含按表覆盖解析）
	s := &Syncer{source: source, config: config}

	_, isChunkHashReader := source.(types.ChunkHashReader)

	out := make([]types.TablePreflight, 0, len(tables))
	for _, tableName := range tables {
		pf := types.TablePreflight{TableName: tableName, Capture: "无"}
		schema, err := source.GetTableSchema(ctx, tableName)
		if err != nil {
			pf.Mode = "unsupported"
			pf.Suggestion = fmt.Sprintf("获取表结构失败，无法探测: %v", err)
			out = append(out, pf)
			continue
		}

		incrCol, incrKind, err := s.pickIncrementColumn(tableName, schema)
		if err == nil {
			// 水位线模式：区分时间戳列与自增主键的捕获能力
			pf.Mode = "watermark"
			pf.IncrementCol = incrCol
			if incrKind == incrTimestamp {
				pf.IncrementKind = "timestamp"
				pf.Capture = "新增+更新"
				pf.Suggestion = fmt.Sprintf("自动推荐增量列 %s（时间戳列）：可捕获新增与更新，推荐保持自动探测", incrCol)
			} else {
				pf.IncrementKind = "number"
				pf.Capture = "仅新增"
				pf.Suggestion = fmt.Sprintf("增量列 %s（自增主键）：只能捕获新增行，UPDATE 不会同步；若该表会被更新，建议增加 updated_at 类时间戳列", incrCol)
			}
			out = append(out, pf)
			continue
		}

		if errors.Is(err, errNoIncrementColumn) {
			// 无增量列：有主键走块 hash 修复，无主键无法增量
			pkCols := primaryKeys(schema)
			if len(pkCols) > 0 && isChunkHashReader {
				pf.Mode = "chunkhash"
				pf.Capture = "新增+更新(无删除)"
				pf.Suggestion = fmt.Sprintf("无时间戳列/自增主键，将使用块 hash 校验修复（主键 %s）：每轮全表比对指纹，能发现 UPDATE 但速度慢于水位线，建议同步一轮后拉长间隔使用", fmt.Sprintf("%d 列", len(pkCols)))
			} else if len(pkCols) == 0 {
				pf.Mode = "unsupported"
				pf.Suggestion = "无增量列且无主键，无法增量同步（块 hash 修复也需要主键定位差异行）；建议为表添加主键，或增量同步时不勾选该表"
			} else {
				pf.Mode = "unsupported"
				pf.Suggestion = "无增量列且源库不支持块 hash 修复（仅 PG 系支持），已跳过"
			}
			out = append(out, pf)
			continue
		}

		pf.Mode = "unsupported"
		pf.Suggestion = fmt.Sprintf("探测失败: %v", err)
		out = append(out, pf)
	}
	return out
}
