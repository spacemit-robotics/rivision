/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    store.go
 * @Brief     :    Industrial Knowledge Store - aggregates SOPs, Workstations, and Violations.
 *                  Provides auto-initialization with sample data.
 * @History   :
 *    2026-10-10 Initial: Week 11-12 ToB Industrial scenario (spec.md §17.2)
 *------------------------------------------------------------------------------
 */

package industrial

import (
	"context"
	"database/sql"
	"log/slog"
)

// IndustrialKnowledge aggregates all industrial knowledge stores.
type IndustrialKnowledge struct {
	SOPStore        SOPStore
	WorkstationStore WorkstationStore
	ViolationStore  ViolationStore
	logger          *slog.Logger
}

// NewIndustrialKnowledge creates a new IndustrialKnowledge with SQLite stores.
func NewIndustrialKnowledge(db *sql.DB) *IndustrialKnowledge {
	knowledge := &IndustrialKnowledge{
		SOPStore:         NewSQLiteSOPStore(db),
		WorkstationStore: NewSQLiteWorkstationStore(db),
		ViolationStore:   NewSQLiteViolationStore(db),
		logger:           slog.Default(),
	}
	return knowledge
}

// Initialize creates tables and seeds sample data.
func (k *IndustrialKnowledge) Initialize(ctx context.Context) error {
	k.logger.Info("initializing industrial knowledge store")

	// Create tables
	if err := k.SOPStore.(*SQLiteSOPStore).EnsureSchema(ctx); err != nil {
		return err
	}
	if err := k.WorkstationStore.(*SQLiteWorkstationStore).EnsureSchema(ctx); err != nil {
		return err
	}
	if err := k.ViolationStore.(*SQLiteViolationStore).EnsureSchema(ctx); err != nil {
		return err
	}

	// Seed sample data
	if err := k.seedSampleData(ctx); err != nil {
		k.logger.Warn("failed to seed sample data", "error", err)
	}

	k.logger.Info("industrial knowledge store initialized")
	return nil
}

// seedSampleData inserts sample SOPs, workstations, and violations.
func (k *IndustrialKnowledge) seedSampleData(ctx context.Context) error {
	// Check if data already exists by trying to count
	var count int
	err := k.SOPStore.(*SQLiteSOPStore).db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sops").Scan(&count)
	if err == nil && count > 0 {
		k.logger.Debug("sample data already exists, skipping seed")
		return nil
	}
	// If query failed (table doesn't exist yet), we'll try to seed anyway

	k.logger.Info("seeding sample industrial data")

	// Sample SOPs
	sampleSOPs := []*SOP{
		{
			ID:       "sop-assembly-001",
			Name:     "产品组装标准流程",
			Category: "assembly",
			Steps: []SOPStep{
				{Order: 1, Description: "检查原材料数量和质量", DurationMinutes: 5, ExpectedResult: "原材料齐全且无损坏"},
				{Order: 2, Description: "佩戴防护手套和护目镜", DurationMinutes: 2, ExpectedResult: "防护装备穿戴正确", Warning: "必须佩戴防护装备"},
				{Order: 3, Description: "按照图纸组装零部件", DurationMinutes: 30, ExpectedResult: "组装完成无缺陷"},
				{Order: 4, Description: "质量检验", DurationMinutes: 10, ExpectedResult: "通过质量检验"},
				{Order: 5, Description: "包装入库", DurationMinutes: 5, ExpectedResult: "包装完好"},
			},
			DurationMins: 52,
			Equipment:    []string{"防护手套", "护目镜", "组装工具", "质量检测仪"},
			SafetyNotes:  "组装区域禁止明火，操作时保持通风",
			Version:      "1.0",
		},
		{
			ID:       "sop-welding-001",
			Name:     "焊接作业标准流程",
			Category: "welding",
			Steps: []SOPStep{
				{Order: 1, Description: "检查焊接设备和气体", DurationMinutes: 10, ExpectedResult: "设备正常气体充足"},
				{Order: 2, Description: "穿戴焊接防护装备", DurationMinutes: 5, ExpectedResult: "防护服、焊接手套、面罩齐全", Warning: "必须使用焊接面罩"},
				{Order: 3, Description: "清理焊接区域", DurationMinutes: 5, ExpectedResult: "区域无易燃物"},
				{Order: 4, Description: "执行焊接操作", DurationMinutes: 45, ExpectedResult: "焊缝均匀无缺陷", Warning: "注意防火"},
				{Order: 5, Description: "检查焊缝质量", DurationMinutes: 10, ExpectedResult: "焊缝合格"},
				{Order: 6, Description: "现场清理", DurationMinutes: 5, ExpectedResult: "无残留焊渣"},
			},
			DurationMins: 80,
			Equipment:    []string{"焊接机", "气体瓶", "焊接面罩", "焊接手套", "防护服"},
			SafetyNotes:  "焊接区域必须配备灭火器，禁止在易燃物附近作业",
			Version:      "1.2",
		},
		{
			ID:       "sop-inspection-001",
			Name:     "产品检验标准流程",
			Category: "quality",
			Steps: []SOPStep{
				{Order: 1, Description: "准备检验工具和标准文档", DurationMinutes: 5, ExpectedResult: "工具校准完成"},
				{Order: 2, Description: "外观检查", DurationMinutes: 15, ExpectedResult: "无明显缺陷"},
				{Order: 3, Description: "尺寸测量", DurationMinutes: 20, ExpectedResult: "尺寸在公差范围内"},
				{Order: 4, Description: "功能测试", DurationMinutes: 30, ExpectedResult: "功能正常"},
				{Order: 5, Description: "记录检验结果", DurationMinutes: 10, ExpectedResult: "记录完整准确"},
			},
			DurationMins: 80,
			Equipment:    []string{"卡尺", "千分尺", "投影仪", "功能测试仪"},
			SafetyNotes:  "遵守实验室安全规范",
			Version:      "1.0",
		},
	}

	for _, sop := range sampleSOPs {
		if err := k.SOPStore.Create(ctx, sop); err != nil {
			k.logger.Warn("failed to create sample SOP", "name", sop.Name, "error", err)
		}
	}

	// Sample Workstations
	sampleWorkstations := []*Workstation{
		{
			ID:             "ws-assembly-01",
			Name:           "组装工位A1",
			Location:       "组装车间-A区",
			Equipment:      []string{"防护手套", "护目镜", "组装工具", "质量检测仪"},
			Capacity:       4,
			Status:         StatusIdle,
			SOPIDs:         []string{"sop-assembly-001"},
			Throughput:     24.5,
			UtilizationRate: 78.5,
		},
		{
			ID:             "ws-welding-01",
			Name:           "焊接工位W1",
			Location:       "焊接车间-东区",
			Equipment:      []string{"焊接机", "气体瓶", "焊接面罩", "焊接手套"},
			Capacity:       2,
			Status:         StatusBusy,
			SOPIDs:         []string{"sop-welding-001"},
			Throughput:     12.0,
			UtilizationRate: 92.0,
		},
		{
			ID:             "ws-qc-01",
			Name:           "质检工位Q1",
			Location:       "质检中心",
			Equipment:      []string{"卡尺", "千分尺", "投影仪", "功能测试仪"},
			Capacity:       3,
			Status:         StatusIdle,
			SOPIDs:         []string{"sop-inspection-001"},
			Throughput:     18.0,
			UtilizationRate: 65.0,
		},
		{
			ID:             "ws-assembly-02",
			Name:           "组装工位A2",
			Location:       "组装车间-A区",
			Equipment:      []string{"防护手套", "护目镜", "组装工具", "质量检测仪"},
			Capacity:       4,
			Status:         StatusMaintenance,
			SOPIDs:         []string{"sop-assembly-001"},
			Throughput:     0,
			UtilizationRate: 0,
		},
	}

	for _, ws := range sampleWorkstations {
		if err := k.WorkstationStore.Create(ctx, ws); err != nil {
			k.logger.Warn("failed to create sample workstation", "name", ws.Name, "error", err)
		}
	}

	k.logger.Info("sample industrial data seeded successfully")
	return nil
}
