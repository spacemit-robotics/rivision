//go:build sqlite_fts5
// +build sqlite_fts5

/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 *
 * @Package   :    migrator
 * @Brief     :    将 detections 表中的 alarm 路径数据迁移到 alarm_events 表
 *                  这是 "以 VLM/alarm 为核心" 方案的历史数据迁移脚本
 *------------------------------------------------------------------------------
 */
package migrator

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Stats 迁移统计
type Stats struct {
	TotalDetections    int
	AlarmDetections    int
	NonAlarmDetections int
	Duplicates         int
	Migrated           int
	Failed             int
}

// Run 执行迁移 (供 CLI 或 main.go 调用)
//
// 参数:
//   - dbPath: SQLite 数据库路径
//   - dryRun: true 仅预览不写入
func Run(dbPath string, dryRun bool) error {
	return RunBatch(dbPath, dryRun, 1000)
}

// RunBatch 与 Run 类似, 可指定批量大小
func RunBatch(dbPath string, dryRun bool, batchSize int) error {
	return migrateAlarmEvents(dbPath, dryRun, batchSize)
}

func migrateAlarmEvents(dbPath string, dryRun bool, batchSize int) error {
	if dryRun {
		fmt.Println("🔍 [DRY RUN] 模式: 仅预览, 不写入数据")
	}

	dsn := dbPath + "?_journal_mode=WAL&_synchronous=NORMAL&_cache_size=10000&_busy_timeout=30000"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open db failed: %w", err)
	}
	defer db.Close()

	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// 检查 alarm_events 表是否存在
	var tableExists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='alarm_events'`).Scan(&tableExists); err != nil {
		return fmt.Errorf("check alarm_events table failed: %w", err)
	}
	if tableExists == 0 {
		return fmt.Errorf("alarm_events 表不存在, 请先运行 worker 让其自动创建")
	}

	// 检查是否已有数据
	var existingCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM alarm_events`).Scan(&existingCount); err != nil {
		return fmt.Errorf("check existing alarm_events failed: %w", err)
	}
	if existingCount > 0 && !dryRun {
		fmt.Printf("⚠️  alarm_events 表已有 %d 条数据, 继续追加迁移...\n", existingCount)
	}

	// 查询 alarm 路径 detections
	query := `SELECT d.id, d.camera_id, d.stream_id, d.timestamp, d.class_name, d.class_zh_name,
		d.description, d.thumbnail_url
		FROM detections d
		WHERE d.thumbnail_url != ''
			AND d.description != ''
			AND d.description NOT LIKE '[Union触发器%'
			AND d.id LIKE '%-%'
			AND LENGTH(d.id) > 10`

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("query detections failed: %w", err)
	}

	stats := &Stats{}

	// 先收集所有数据到内存
	type rowData struct {
		id, cameraID, streamID, className, classZhName, description, thumbnailURL string
		timestamp int64
	}
	var allRows []rowData

	for rows.Next() {
		var r rowData
		if err := rows.Scan(&r.id, &r.cameraID, &r.streamID, &r.timestamp, &r.className, &r.classZhName, &r.description, &r.thumbnailURL); err != nil {
			stats.Failed++
			continue
		}
		allRows = append(allRows, r)
		stats.TotalDetections++
	}
	rows.Close()

	if stats.TotalDetections == 0 {
		fmt.Println("✅ 没有符合条件的 alarm 路径数据需要迁移")
		return nil
	}

	fmt.Printf("📋 找到 %d 条符合条件的数据, 开始处理...\n", stats.TotalDetections)

	// 处理每行数据
	for i, r := range allRows {
		alarmID := extractAlarmID(r.id, r.className)
		if alarmID == "" {
			stats.NonAlarmDetections++
			continue
		}

		vlmStatus := determineVLMStatus(r.description, r.classZhName)
		if vlmStatus == "" {
			stats.NonAlarmDetections++
			continue
		}

		stats.AlarmDetections++

		classNamesJSON := `["` + r.className + `"]`
		classZhNamesJSON := `["` + r.className + `"]`
		if r.classZhName != "" && r.classZhName != r.className {
			classZhNamesJSON = `["` + r.classZhName + `"]`
		}

		ruleName := r.classZhName
		if strings.Contains(r.description, ":") {
			parts := strings.SplitN(r.description, ":", 2)
			if len(parts) == 2 && len(parts[0]) < 20 {
				ruleName = parts[0]
			}
		}

		if dryRun {
			fmt.Printf("  [DRY] alarm_id=%s camera=%s class=%s vlm_status=%s\n", alarmID, r.cameraID, r.className, vlmStatus)
			stats.Migrated++
			continue
		}

		insertQuery := `INSERT OR IGNORE INTO alarm_events
			(alarm_id, camera_id, stream_id, occurred_at, rule_name, class_names, class_zh_names,
			 vlm_status, vlm_description, clean_snapshot)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

		result, err := db.ExecContext(ctx, insertQuery,
			alarmID,
			r.cameraID,
			r.streamID,
			r.timestamp,
			ruleName,
			classNamesJSON,
			classZhNamesJSON,
			vlmStatus,
			r.description,
			r.thumbnailURL,
		)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed") {
				stats.Duplicates++
				continue
			}
			stats.Failed++
			continue
		}

		affected, _ := result.RowsAffected()
		if affected > 0 {
			stats.Migrated++
		} else {
			stats.Duplicates++
		}

		if (i+1)%100 == 0 {
			fmt.Printf("  已处理 %d/%d 条...\n", i+1, len(allRows))
		}
	}

	// 打印统计
	fmt.Println()
	fmt.Println("=" + strings.Repeat("=", 60))
	fmt.Println("📊 迁移统计报告")
	fmt.Println("=" + strings.Repeat("=", 60))
	fmt.Printf("  总查询 detections 数: %d\n", stats.TotalDetections)
	fmt.Printf("  符合条件 (alarm):    %d\n", stats.AlarmDetections)
	fmt.Printf("  不符合条件 (skip):   %d\n", stats.NonAlarmDetections)
	if !dryRun {
		fmt.Printf("  已迁移到 alarm_events: %d\n", stats.Migrated)
		fmt.Printf("  重复跳过:            %d\n", stats.Duplicates)
		fmt.Printf("  失败:                %d\n", stats.Failed)
	}
	fmt.Println("=" + strings.Repeat("=", 60))

	if dryRun {
		fmt.Println("🔍 以上为预览数据, 实际迁移需要去掉 --dry-run 参数")
	}

	return nil
}

// extractAlarmID 从 detections.id 提取 alarm_id
func extractAlarmID(detectionID, className string) string {
	suffix := "-" + className
	if !strings.HasSuffix(detectionID, suffix) {
		return ""
	}
	alarmID := strings.TrimSuffix(detectionID, suffix)

	if len(alarmID) < 8 {
		return ""
	}

	if strings.HasPrefix(alarmID, "task") {
		return ""
	}

	if len(alarmID) > 0 && alarmID[0] >= '0' && alarmID[0] <= '9' {
		return ""
	}

	if !strings.Contains(alarmID, "-") {
		return ""
	}

	return alarmID
}

// determineVLMStatus 判断 VLM 富化状态
func determineVLMStatus(description, className string) string {
	if description == "" {
		return ""
	}

	if strings.Contains(description, ":") {
		parts := strings.SplitN(description, ":", 2)
		if len(parts) == 2 && len(parts[0]) < 20 && len(parts[1]) > 5 {
			return "completed"
		}
	}

	if len(description) > 5 {
		return "failed"
	}

	return ""
}
