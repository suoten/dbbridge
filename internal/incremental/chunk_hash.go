// Package incremental - chunk_hash.go 无增量列表的"块 hash 校验修复"同步。
//
// 背景：既无 updated_at 类时间戳列也无可用自增主键的表（如雷诺场景的
// device_recalculate），水位线增量无从下手，此前只能跳过。块 hash 方案：
// 按主键游标分块，服务端计算每行整行指纹（md5(row_to_json)，只传指纹
// 不传行数据），源/目标按主键点查比对——指纹不同或缺行 → 回读源行
// UPSERT 修复。能发现 UPDATE；DELETE 为已知边界（目标端多余行不删除，
// 仅计数提示），与水位线方案的边界一致。
//
// 适用前提：表有主键（复合主键亦可）；源/目标为同大版本 PG。
package incremental

import (
	"context"
	"fmt"
	"strings"

	types "dbbridge/pkg"
)

// chunkHashKey 主键值转稳定键字符串（源/目标比对用）
func chunkHashKey(keys []any) string {
	parts := make([]string, len(keys))
	for i, v := range keys {
		if v == nil {
			parts[i] = "<NULL>"
			continue
		}
		if b, ok := v.([]byte); ok {
			parts[i] = string(b)
			continue
		}
		parts[i] = fmt.Sprintf("%v", v)
	}
	return strings.Join(parts, "\x1f")
}

// chunkHashSyncTable 对无增量列但有主键的表执行一轮块 hash 校验修复。
// hashReader 读源表指纹；tgtHashReader 读目标表指纹（必须是目标库的适配器，
// 两者混用会把点查打回源库、比对恒等造成"假一致"）。
// 返回本轮修复（重搬）的行数。
func (s *Syncer) chunkHashSyncTable(ctx context.Context, hashReader, tgtHashReader types.ChunkHashReader,
	upserter types.UpsertWriter, tableName string) (int64, error) {

	schema, err := s.source.GetTableSchema(ctx, tableName)
	if err != nil {
		return 0, fmt.Errorf("获取源表结构失败: %w", err)
	}

	targetName := s.resolveTargetName(tableName)
	pkCols := primaryKeys(schema)
	if len(pkCols) == 0 {
		return 0, fmt.Errorf("%w: 表 %s 无增量列且无主键，块 hash 校验也无法进行", errNoIncrementColumn, tableName)
	}

	if err := s.ensureTargetTable(ctx, tableName, targetName, schema); err != nil {
		return 0, err
	}

	// 写入列：排除生成列（与全量迁移/水位线增量行为一致）
	columns := make([]string, 0, len(schema.Columns))
	for _, c := range schema.Columns {
		if !c.Generated {
			columns = append(columns, c.Name)
		}
	}

	// 块大小：复用 batchSize 配置，钳制到 [100, 5000]（过小查询次数爆炸，过大参数超限）
	chunkSize := s.config.BatchSize
	if chunkSize < 100 {
		chunkSize = 100
	}
	if chunkSize > 5000 {
		chunkSize = 5000
	}

	s.log("INFO", tableName, fmt.Sprintf("无增量列（%d 列主键），执行块 hash 校验修复（每块 %d 行）", len(pkCols), chunkSize))

	var totalFixed int64
	var totalMissingInTarget int64
	cursor := []any(nil)
	for {
		if ctx.Err() != nil {
			return totalFixed, fmt.Errorf("同步已取消")
		}

		// 1. 源表按主键游标取一批 (pk..., 行指纹)
		srcRows, err := hashReader.ReadChunkHashes(ctx, tableName, pkCols, cursor, chunkSize)
		if err != nil {
			return totalFixed, fmt.Errorf("读取源表行指纹失败: %w", err)
		}
		if len(srcRows) == 0 {
			break
		}

		// 2. 目标表按主键集合点查行指纹
		keys := make([][]any, len(srcRows))
		srcHashMap := make(map[string]string, len(srcRows))
		for i, r := range srcRows {
			keys[i] = r.Keys
			srcHashMap[chunkHashKey(r.Keys)] = r.Hash
		}
		tgtRows, err := tgtHashReader.ReadChunkHashesByKeys(ctx, targetName, pkCols, keys)
		if err != nil {
			return totalFixed, fmt.Errorf("读取目标表行指纹失败: %w", err)
		}
		tgtHashMap := make(map[string]string, len(tgtRows))
		for _, r := range tgtRows {
			tgtHashMap[chunkHashKey(r.Keys)] = r.Hash
		}

		// 3. 比对：源有目标无（缺行）或指纹不同（内容变更）→ 回读源行 UPSERT 修复
		var diffKeys [][]any
		for _, r := range srcRows {
			k := chunkHashKey(r.Keys)
			tgtHash, ok := tgtHashMap[k]
			if !ok || tgtHash != r.Hash {
				diffKeys = append(diffKeys, r.Keys)
			}
		}

		if len(diffKeys) > 0 {
			fixRows, err := hashReader.ReadRowsByKeys(ctx, tableName, pkCols, diffKeys)
			if err != nil {
				return totalFixed, fmt.Errorf("回读差异行失败: %w", err)
			}
			if err := upserter.WriteDataUpsert(ctx, targetName, pkCols, columns, fixRows); err != nil {
				return totalFixed, fmt.Errorf("写入修复行失败: %w", err)
			}
			totalFixed += int64(len(fixRows))
			s.log("WARN", tableName, fmt.Sprintf("发现 %d 行差异（缺行/内容变更），已修复", len(diffKeys)))
		}

		// 4. 目标有源无 = 源端 DELETE（水位线/块 hash 方案共同边界），仅计数提示
		if len(srcRows) < len(tgtRows) {
			totalMissingInTarget += int64(len(tgtRows) - len(srcRows))
		}

		// 游标推进：末行主键值
		cursor = srcRows[len(srcRows)-1].Keys
		if len(srcRows) < chunkSize {
			break
		}
	}

	if totalFixed == 0 && totalMissingInTarget == 0 {
		s.log("INFO", tableName, "块 hash 校验完成：源目标一致，无需修复")
	} else {
		if totalFixed > 0 {
			s.log("INFO", tableName, fmt.Sprintf("块 hash 校验完成：已修复 %d 行", totalFixed))
		}
		if totalMissingInTarget > 0 {
			s.log("WARN", tableName, fmt.Sprintf("目标端存在 %d 行源端已删除的行：DELETE 不在同步范围（水位线/块 hash 方案共同边界），如需清理请手动处理", totalMissingInTarget))
		}
	}
	return totalFixed, nil
}
