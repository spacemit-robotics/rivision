/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    collector.go
 * @Package   :    metrics
 * @Brief     :    系统 & AI 指标采集器，统一收集后写入 nodeMgr
 * @Component :    Metrics Collection
 * @Adapted  :    从 v2 迁移，适配 vision-taskd (v3)
 *
 * @Architecture:
 *   周期性 (每 5s) 采集两路指标:
 *     1. 系统指标 (/proc/stat, /proc/meminfo) — prometheus/procfs
 *        CPU% 使用差值法: (busy_delta / total_delta) × 100
 *     2. AI 指标 (vision-taskd Health API) — 任务数作为活跃流代理
 *        vision-taskd 不直接暴露 FPS/NPU 使用率，
 *        使用 TaskCount 作为 ActiveStreams 的近似值
 *
 * @Note:
 *   所有指标均使用差值法计算瞬时利用率，而非累积平均值。
 *   第一次采集时 prev==nil，不计算，保留指标为 0。
 *
 * @See Also:
 *   - node.Manager.UpdateMetrics()
 *   - visiontask.Client.GetHealth()
 *   - rivision_worker/worker_app/internal/metrics/collector.go
 *------------------------------------------------------------------------------
 */

package metrics

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/procfs"
	"github.com/rivision/rivision_worker/worker_app/internal/node"
	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// cpuSample CPU 累积计数器快照 (来自 /proc/stat, jiffies 累积值)
type cpuSample struct {
	TickUser   float64 // User + Nice ticks
	TickOther float64 // System + IRQ + SoftIRQ + Steal ticks
	TickIdle  float64 // Idle + Iowait ticks
	TickTotal float64 // TickUser + TickOther + TickIdle
}

// npuSample NPU 核累积计数器快照 (来自 /proc/stat 核 8-15)
type npuSample struct {
	PerCore []cpuSample // 每个 NPU 核的 tick 快照，长度 = npuCoreCount
}

// vtSample vision-taskd 快照 (来自 GetHealth)
type vtSample struct {
	TaskCount int
	Timestamp time.Time
}

// Collector 指标采集器
type Collector struct {
	vtClient *visiontask.Client
	nodeMgr  *node.Manager

	interval time.Duration
	stopCh   chan struct{}

	mu           sync.Mutex
	prevCPU      *cpuSample  // 上一拍 CPU 快照 (差值计算用)
	prevNPU      *npuSample // 上一拍 NPU 快照 (差值计算用)
	prevVT       *vtSample  // 上一拍 vision-taskd 快照
	npuCoreCount int        // NPU 核心数 (默认 1)
}

// detectNPUCoreCount 检测 NPU 核心数.
//
// 架构说明 (Spacemit K3 SoC):
//   CPU 0-7  : 通用 ARM Cortex-A core (8 核)
//   CPU 8-15 : NPU 神经网络处理单元 (8 核)
//
// 实现原理:
//   1. 读取 /proc/cpuinfo 所有 processor 条目
//   2. 找到 max processor number，即 total cpu + npu cores
//   3. 假设 NPU 从索引 8 开始，npu_cores = max_processor - 7
//      (若 max < 8，则没有 NPU 节点，返回 1 作为安全值)
//   4. 典型 K3: max_processor = 15 → npu_cores = 15 - 7 = 8
func detectNPUCoreCount() int {
	const npuStartIndex = 8 // Spacemit K3: NPU 从 CPU 索引 8 开始

	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		logger.Warn().Err(err).Msg("Failed to read /proc/cpuinfo, assuming npu_cores=1")
		return 1
	}

	maxProcessor := -1
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "processor") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				val, err := strconv.Atoi(strings.TrimSpace(parts[1]))
				if err == nil && val > maxProcessor {
					maxProcessor = val
				}
			}
		}
	}

	if maxProcessor < npuStartIndex {
		logger.Warn().Int("max_processor", maxProcessor).Msg("No NPU cores detected (max processor < 8), using npu_cores=1")
		return 1
	}

	npuCores := maxProcessor - npuStartIndex + 1
	logger.Info().Int("npu_cores", npuCores).Int("max_processor", maxProcessor).Msg("NPU core count detected")
	return npuCores
}

// NewCollector 创建指标采集器 (适配 vision-taskd)
func NewCollector(vtClient *visiontask.Client, nodeMgr *node.Manager, interval time.Duration) *Collector {
	npuCores := detectNPUCoreCount()

	return &Collector{
		vtClient:     vtClient,
		nodeMgr:      nodeMgr,
		interval:     interval,
		stopCh:       make(chan struct{}),
		npuCoreCount: npuCores,
	}
}

// Start 启动采集
func (c *Collector) Start(ctx context.Context) {
	go c.run(ctx)
}

func (c *Collector) run(ctx context.Context) {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	logger.Info().Int("npu_cores", c.npuCoreCount).Dur("interval", c.interval).Msg("Metrics collector started (vision-taskd mode)")

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.collectOnce(ctx)
		}
	}
}

// Stop 停止采集
func (c *Collector) Stop() {
	close(c.stopCh)
}

func (c *Collector) collectOnce(ctx context.Context) {
	m := &node.Metrics{}

	// 1. 系统指标 (CPU/NPU/Memory) - 从 /proc/stat 采集
	cpuPct, memPct, npuPct := c.collectSystemMetrics()
	m.CPUPercent = cpuPct
	m.MemoryPercent = memPct
	m.NPUPercent = npuPct

	// 2. vision-taskd 指标 (活跃任务数)
	if vtMetrics := c.collectVTMMetrics(ctx); vtMetrics != nil {
		m.ActiveStreams = vtMetrics.ActiveStreams
		m.FPSAvg = vtMetrics.FPSAvg
	}

	// 更新 nodeMgr
	c.nodeMgr.UpdateMetrics(m)
}

// collectSystemMetrics CPU / NPU / Memory 差值法
func (c *Collector) collectSystemMetrics() (cpuPct, memPct, npuPct float64) {
	stat, err := procfs.NewStat()
	if err != nil {
		logger.Debug().Err(err).Msg("Failed to read /proc/stat")
		return 0, 0, 0
	}

	// ── CPU 总利用率 (核 0-7) ─────────────────────────────────────────
	tot := stat.CPUTotal
	busyTicks := tot.User + tot.Nice + tot.System + tot.IRQ + tot.SoftIRQ + tot.Steal
	idleTicks := tot.Idle + tot.Iowait
	totalTicks := busyTicks + idleTicks

	currCPU := &cpuSample{
		TickUser:  tot.User + tot.Nice,
		TickOther: tot.System + tot.IRQ + tot.SoftIRQ + tot.Steal,
		TickIdle:  idleTicks,
		TickTotal: totalTicks,
	}

	c.mu.Lock()
	if c.prevCPU != nil {
		prev := c.prevCPU
		deltaTotal := currCPU.TickTotal - prev.TickTotal
		deltaBusy := (currCPU.TickUser - prev.TickUser) + (currCPU.TickOther - prev.TickOther)
		if deltaTotal > 0 {
			cpuPct = deltaBusy / deltaTotal * 100.0
		}
	}
	c.prevCPU = currCPU

	// ── NPU 核利用率 (核 8-15) ───────────────────────────────────────────
	npuStart := 8
	npuEnd := npuStart + c.npuCoreCount
	if npuEnd > len(stat.CPU) {
		npuEnd = len(stat.CPU)
	}

	var npuAvgPct float64
	currNPU := &npuSample{PerCore: make([]cpuSample, 0, c.npuCoreCount)}
	coreCount := 0

	for idx := npuStart; idx < npuEnd; idx++ {
		core := stat.CPU[int64(idx)]
		busy := core.User + core.Nice + core.System + core.IRQ + core.SoftIRQ + core.Steal
		idle := core.Idle + core.Iowait
		total := busy + idle

		sample := cpuSample{
			TickUser:  core.User + core.Nice,
			TickOther: core.System + core.IRQ + core.SoftIRQ + core.Steal,
			TickIdle:  idle,
			TickTotal: total,
		}
		currNPU.PerCore = append(currNPU.PerCore, sample)

		if c.prevNPU != nil && idx-8 < len(c.prevNPU.PerCore) {
			prev := c.prevNPU.PerCore[idx-8]
			deltaTotal := sample.TickTotal - prev.TickTotal
			deltaBusy := (sample.TickUser - prev.TickUser) + (sample.TickOther - prev.TickOther)
			if deltaTotal > 0 {
				npuAvgPct += deltaBusy / deltaTotal * 100.0
				coreCount++
			}
		}
	}

	if coreCount > 0 {
		npuPct = npuAvgPct / float64(coreCount)
	}
	c.prevNPU = currNPU
	c.mu.Unlock()

	// ── 内存利用率 ────────────────────────────────────────────────────────
	if memFS, err := procfs.NewDefaultFS(); err != nil {
		logger.Debug().Err(err).Msg("Failed to create proc FS")
	} else if mi, err := memFS.Meminfo(); err != nil {
		logger.Debug().Err(err).Msg("Failed to read /proc/meminfo")
	} else if mi.MemTotal != nil && *mi.MemTotal > 0 {
		used := float64(*mi.MemTotal - derefOr(mi.MemFree, 0) - derefOr(mi.Cached, 0) - derefOr(mi.Buffers, 0))
		memPct = used / float64(*mi.MemTotal) * 100.0
	}

	return cpuPct, memPct, npuPct
}

// VTMMetrics vision-taskd 指标快照
type VTMMetrics struct {
	ActiveStreams int
	FPSAvg       float64
}

// collectVTMMetrics 从 vision-taskd 获取指标
func (c *Collector) collectVTMMetrics(ctx context.Context) *VTMMetrics {
	if c.vtClient == nil || !c.vtClient.IsConnected() {
		return nil
	}

	// 使用 GetHealth 作为活跃任务数
	health, err := c.vtClient.GetHealth(ctx)
	if err != nil {
		logger.Debug().Err(err).Msg("Failed to get vision-taskd health")
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	currVT := &vtSample{
		TaskCount: health.TaskCount,
		Timestamp: time.Now(),
	}

	result := &VTMMetrics{
		ActiveStreams: health.TaskCount,
		// vision-taskd 不直接暴露 FPS，使用任务数作为代理
		// 未来如果有 FPS API 可以补充
		FPSAvg: 0,
	}

	// 计算任务数变化率作为近似 FPS 指标
	if c.prevVT != nil {
		dt := currVT.Timestamp.Sub(c.prevVT.Timestamp).Seconds()
		if dt > 0 {
			deltaTasks := currVT.TaskCount - c.prevVT.TaskCount
			if deltaTasks > 0 {
				result.FPSAvg = float64(deltaTasks) / dt
			}
		}
	}

	c.prevVT = currVT
	return result
}

func derefOr(v *uint64, def uint64) uint64 {
	if v == nil {
		return def
	}
	return *v
}
