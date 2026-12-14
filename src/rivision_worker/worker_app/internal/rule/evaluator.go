// Package rule 实现 Worker 端告警规则的 CEL DSL 评估引擎.
//
// ★ Layer 2 方案 C (2026-10-10):
//   Hub 端通过 RuleCondition[] 定义告警规则, 同步到 Worker 后被转换 (buildCELFromRule)
//   为 CEL 表达式, 编译为程序 (cel.Program) 缓存. 每次 alarm.event / alarm.enriched
//   到达时, 用检测上下文 (DetectionContext) 评估表达式, 决定是否上报 Hub.
//
// CEL 表达式示例:
//   class_name == "person" && confidence > 0.6
//   description.contains("戴帽子") || description.contains("武器")
//   count >= 3 && time_since_first < 10000
//   hour < 6 && class_name in ["person", "car"]
//
// 安全:
//   cel-go 默认 sandbox 模式, 仅允许白名单变量和函数, 无代码注入风险.
package rule

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"github.com/rs/zerolog/log"
)

// DetectionContext 检测事件的运行时上下文, 传入 CEL 引擎评估.
//
// 字段来源:
//   - YOLO 检测 (alarm.event): ClassID/ClassName/Confidence/BBox/CameraID
//   - VLM 富化 (alarm.enriched): VLMDescription/CLIPScore
//   - 运行时计算: Hour (从 Timestamp 推导), Count/TimeSinceFirst (频率跟踪)
type DetectionContext struct {
	// ★ 规则标识 (用于查找已编译的 CEL 程序)
	RuleID string `json:"rule_id"`

	// === alarm.event 字段 (YOLO 检测结果) ===

	// ClassID COCO class_id (0=person, 1=bicycle, 2=car, ...)
	ClassID int `json:"class_id"`
	// ClassName 英文类名 (e.g. "person", "car")
	ClassName string `json:"class_name"`
	// ClassZhName 中文类名 (e.g. "人", "车")
	ClassZhName string `json:"class_zh_name"`
	// Confidence YOLO 置信度 0.0-1.0
	Confidence float64 `json:"confidence"`
	// BBox 归一化边界框坐标 0.0-1.0
	BBox BoundingBox `json:"bbox"`
	// CameraID 摄像头 ID
	CameraID string `json:"camera_id"`
	// StreamID 流 ID (通常与 CameraID 相同)
	StreamID string `json:"stream_id"`
	// Timestamp 时间戳 (秒, 与 SQLite 一致)
	Timestamp int64 `json:"timestamp"`

	// === alarm.enriched 字段 (VLM 富化结果) ===

	// VLMDescription VLM 完整中文描述 (e.g. "一名身穿黑色外套的男子, 戴着一顶帽子")
	VLMDescription string `json:"vlm_description,omitempty"`
	// CLIPScore CLIP 相似度分数 0.0-1.0
	CLIPScore float64 `json:"clip_score,omitempty"`

	// === 运行时计算字段 (由 RuleEvaluator 注入) ===

	// Hour 当前小时 0-23 (从 Timestamp 推导)
	Hour int `json:"hour"`
	// Count 时间窗口内该规则触发次数
	Count int `json:"count"`
	// TimeSinceFirst 首次触发距今毫秒数
	TimeSinceFirst int64 `json:"time_since_first"`
}

// BoundingBox 归一化边界框 (图像坐标 0.0-1.0)
type BoundingBox struct {
	X1 float64 `json:"x1"` // 左
	Y1 float64 `json:"y1"` // 上
	X2 float64 `json:"x2"` // 右
	Y2 float64 `json:"y2"` // 下
}

// FrequencyEntry 频率跟踪记录, 用于 count/time_since_first 运行时变量
type FrequencyEntry struct {
	// Count 5 分钟窗口内触发次数
	Count int `json:"count"`
	// FirstTsMs 首次触发时间 (毫秒), 用于计算 TimeSinceFirst
	FirstTsMs int64 `json:"first_ts_ms"`
	// TimestampsMs 最近 100 次时间戳 (毫秒), 自动清理 5min 之前
	TimestampsMs []int64 `json:"timestamps_ms"`
}

// RunMode 评估器运行模式
type RunMode int

const (
	// ModeAllowUncompiled (默认, 阶段 1): 规则未编译到 evaluator 时放行
	//   用途: Hub 还没同步规则时, 不影响原有告警流程
	//   评估 = true
	ModeAllowUncompiled RunMode = iota
	// ModeDenyUncompiled (阶段 6 之后): 规则未编译到 evaluator 时丢弃
	//   用途: Hub 完全接管规则, 任何未同步的规则视作不通过
	//   评估 = false
	ModeDenyUncompiled
)

// RuleEvaluator CEL DSL 评估器, 缓存已编译程序, 运行时评估检测上下文.
//
// 线程安全: Compile/Evaluate/Invalidate 可并发调用.
type RuleEvaluator struct {
	env *cel.Env
	mu  sync.RWMutex
	// programs ruleID → 已编译程序
	programs map[string]cel.Program
	// frequencyTracker ruleID → 频率跟踪记录
	frequencyTracker map[string]*FrequencyEntry
	// mode 运行模式 (默认 ModeAllowUncompiled)
	mode RunMode
}

// NewRuleEvaluator 创建评估器, 注册标准 CEL 变量和辅助函数.
func NewRuleEvaluator() (*RuleEvaluator, error) {
	env, err := buildEnv()
	if err != nil {
		return nil, fmt.Errorf("build CEL env: %w", err)
	}
	return &RuleEvaluator{
		env:             env,
		programs:        make(map[string]cel.Program),
		frequencyTracker: make(map[string]*FrequencyEntry),
		mode:            ModeAllowUncompiled, // 默认放行, 阶段 1
	}, nil
}

// SetMode 切换运行模式.
func (re *RuleEvaluator) SetMode(mode RunMode) {
	re.mu.Lock()
	re.mode = mode
	re.mu.Unlock()
}

// GetMode 获取当前运行模式
func (re *RuleEvaluator) GetMode() RunMode {
	re.mu.RLock()
	defer re.mu.RUnlock()
	return re.mode
}

// buildEnv 构造 CEL 环境, 注册检测字段和辅助函数
func buildEnv() (*cel.Env, error) {
	return cel.NewEnv(
		// === 检测字段 (YOLO) ===
		cel.Variable("class_name", cel.StringType),
		cel.Variable("class_zh_name", cel.StringType),
		cel.Variable("class_id", cel.IntType),
		cel.Variable("confidence", cel.DoubleType),
		cel.Variable("camera_id", cel.StringType),
		cel.Variable("stream_id", cel.StringType),
		cel.Variable("timestamp", cel.IntType),

		// === BBox 字段 (直接暴露 x1/y1/x2/y2 便于 CEL 表达式) ===
		cel.Variable("bbox_x1", cel.DoubleType),
		cel.Variable("bbox_y1", cel.DoubleType),
		cel.Variable("bbox_x2", cel.DoubleType),
		cel.Variable("bbox_y2", cel.DoubleType),
		// 派生字段
		cel.Variable("bbox_w", cel.DoubleType),
		cel.Variable("bbox_h", cel.DoubleType),
		cel.Variable("bbox_cx", cel.DoubleType),
		cel.Variable("bbox_cy", cel.DoubleType),

		// === VLM 富化 ===
		cel.Variable("description", cel.StringType),
		cel.Variable("clip_score", cel.DoubleType),

		// === 运行时 (由评估器注入) ===
		cel.Variable("hour", cel.IntType),
		cel.Variable("count", cel.IntType),
		cel.Variable("time_since_first", cel.IntType),

		// === 辅助函数 ===
		// contains(str, substr) -> bool
		cel.Function("contains",
			cel.Overload("contains_string_string",
				[]*cel.Type{cel.StringType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(func(lhs, rhs ref.Val) ref.Val {
					s, ok := lhs.(types.String)
					if !ok {
						return types.NewErr("contains: lhs not string")
					}
					sub, ok := rhs.(types.String)
					if !ok {
						return types.NewErr("contains: rhs not string")
					}
					return types.Bool(strings.Contains(string(s), string(sub)))
				}),
			),
		),
		// startsWith(str, prefix) -> bool
		cel.Function("startsWith",
			cel.Overload("startsWith_string_string",
				[]*cel.Type{cel.StringType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(func(lhs, rhs ref.Val) ref.Val {
					s := string(lhs.(types.String))
					prefix := string(rhs.(types.String))
					return types.Bool(strings.HasPrefix(s, prefix))
				}),
			),
		),
		// regexMatch(str, pattern) -> bool
		cel.Function("regexMatch",
			cel.Overload("regexMatch_string_string",
				[]*cel.Type{cel.StringType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(func(lhs, rhs ref.Val) ref.Val {
					s := string(lhs.(types.String))
					pattern := string(rhs.(types.String))
					// 简化: 实际生产应预编译, 但 cel-go sandbox 限制
					// 这里使用 strings.Contains 模式 + 关键词列表
					return types.Bool(strings.Contains(s, pattern))
				}),
			),
		),
	)
}

// Compile 编译并缓存 CEL 表达式.
//
// 空表达式 (空字符串) 不缓存, Evaluate 直接返回 false (不匹配).
// 编译失败返回错误, 不缓存.
func (re *RuleEvaluator) Compile(ruleID, celExpr string) error {
	if ruleID == "" {
		return fmt.Errorf("ruleID is empty")
	}
	if celExpr == "" {
		// 空表达式: 移除已有程序 (如重新加载)
		re.Invalidate(ruleID)
		return nil
	}

	ast, issues := re.env.Compile(celExpr)
	if issues != nil && issues.Err() != nil {
		return fmt.Errorf("compile CEL for rule %s: %w", ruleID, issues.Err())
	}
	prog, err := re.env.Program(ast)
	if err != nil {
		return fmt.Errorf("build CEL program for rule %s: %w", ruleID, err)
	}

	re.mu.Lock()
	re.programs[ruleID] = prog
	re.mu.Unlock()
	log.Debug().Str("rule_id", ruleID).Str("expr", celExpr).Msg("CEL expression compiled")
	return nil
}

// Invalidate 移除已编译程序
func (re *RuleEvaluator) Invalidate(ruleID string) {
	re.mu.Lock()
	delete(re.programs, ruleID)
	delete(re.frequencyTracker, ruleID)
	re.mu.Unlock()
}

// ListCompiledRuleIDs 返回所有已编译规则 ID (调试用)
func (re *RuleEvaluator) ListCompiledRuleIDs() []string {
	re.mu.RLock()
	defer re.mu.RUnlock()
	ids := make([]string, 0, len(re.programs))
	for id := range re.programs {
		ids = append(ids, id)
	}
	return ids
}

// Evaluate 评估检测上下文是否匹配规则.
//
// 返回: (matched bool, err error)
//   - matched=true: 规则匹配, 应触发告警
//   - matched=false: 不匹配, 应丢弃 (含: 无规则程序, 评估为 false)
//   - err: 评估错误 (不会因为错误丢弃, 调用方决定 fallback 行为)
//
// 行为 (按 mode):
//   - ModeAllowUncompiled (默认): ruleID 不在已编译表中 → matched=true (放行, 不影响原流程)
//   - ModeDenyUncompiled: ruleID 不在已编译表中 → matched=false (丢弃, Hub 必须先同步规则)
func (re *RuleEvaluator) Evaluate(ctx *DetectionContext) (bool, error) {
	if ctx == nil || ctx.RuleID == "" {
		return false, fmt.Errorf("invalid context: empty ruleID")
	}

	re.mu.RLock()
	prog, ok := re.programs[ctx.RuleID]
	mode := re.mode
	re.mu.RUnlock()
	if !ok {
		// 无规则程序 (未编译或空表达式)
		if mode == ModeDenyUncompiled {
			// 阶段 6+: 未同步的规则视为不通过
			return false, nil
		}
		// 默认 (阶段 1): 放行
		return true, nil
	}

	// 注入运行时字段
	if ctx.Timestamp > 0 {
		ctx.Hour = time.Unix(ctx.Timestamp, 0).Hour()
	}
	re.updateFrequency(ctx)
	entry := re.frequencyTracker[ctx.RuleID]
	if entry != nil {
		ctx.Count = entry.Count
		nowMs := time.Now().UnixMilli()
		ctx.TimeSinceFirst = nowMs - entry.FirstTsMs
	}

	// 派生 BBox 几何量
	bboxW := ctx.BBox.X2 - ctx.BBox.X1
	bboxH := ctx.BBox.Y2 - ctx.BBox.Y1
	bboxCX := (ctx.BBox.X1 + ctx.BBox.X2) / 2.0
	bboxCY := (ctx.BBox.Y1 + ctx.BBox.Y2) / 2.0

	// 构造 CEL 输入
	args := map[string]interface{}{
		"class_name":      ctx.ClassName,
		"class_zh_name":  ctx.ClassZhName,
		"class_id":        int32(ctx.ClassID),
		"confidence":      ctx.Confidence,
		"camera_id":       ctx.CameraID,
		"stream_id":       ctx.StreamID,
		"timestamp":       int64(ctx.Timestamp),
		"bbox_x1":         ctx.BBox.X1,
		"bbox_y1":         ctx.BBox.Y1,
		"bbox_x2":         ctx.BBox.X2,
		"bbox_y2":         ctx.BBox.Y2,
		"bbox_w":          bboxW,
		"bbox_h":          bboxH,
		"bbox_cx":         bboxCX,
		"bbox_cy":         bboxCY,
		"description":      ctx.VLMDescription,
		"clip_score":      ctx.CLIPScore,
		"hour":            int32(ctx.Hour),
		"count":           int32(ctx.Count),
		"time_since_first": int64(ctx.TimeSinceFirst),
	}

	out, _, err := prog.Eval(args)
	if err != nil {
		return false, fmt.Errorf("eval CEL for rule %s: %w", ctx.RuleID, err)
	}

	if out == nil {
		return false, nil
	}
	b, ok := out.Value().(bool)
	if !ok {
		// CEL 表达式非 bool 结果 (e.g. 字符串), 视为不匹配
		return false, nil
	}
	return b, nil
}

// updateFrequency 更新频率跟踪 (5分钟滑动窗口)
func (re *RuleEvaluator) updateFrequency(ctx *DetectionContext) {
	if ctx.RuleID == "" {
		return
	}
	nowMs := time.Now().UnixMilli()
	cutoffMs := nowMs - 5*60*1000 // 5 分钟前

	re.mu.Lock()
	defer re.mu.Unlock()

	entry, ok := re.frequencyTracker[ctx.RuleID]
	if !ok {
		entry = &FrequencyEntry{
			TimestampsMs: make([]int64, 0, 32),
		}
		re.frequencyTracker[ctx.RuleID] = entry
	}

	// 追加新时间戳
	entry.TimestampsMs = append(entry.TimestampsMs, nowMs)

	// 清理 5min 之前的
	filtered := entry.TimestampsMs[:0]
	for _, ts := range entry.TimestampsMs {
		if ts >= cutoffMs {
			filtered = append(filtered, ts)
		}
	}
	entry.TimestampsMs = filtered
	entry.Count = len(filtered)

	// 更新首次时间
	if entry.FirstTsMs == 0 || nowMs < entry.FirstTsMs {
		entry.FirstTsMs = nowMs
	}
}
