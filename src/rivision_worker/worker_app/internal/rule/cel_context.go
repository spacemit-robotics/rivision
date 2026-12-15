// Package rule 实现 Worker 端告警规则的 CEL DSL 评估引擎.
//
// ★ Layer 2 方案 C (2026-10-10):
//
//	Hub 端通过 RuleCondition[] 定义告警规则, 同步到 Worker 后被转换 (buildCELFromRule)
//	为 CEL 表达式, 编译为程序 (cel.Program) 缓存. 每次 alarm.event / alarm.enriched
//	到达时, 用检测上下文 (DetectionContext) 评估表达式, 决定是否上报 Hub.
//
// CEL 表达式示例:
//
//	class_name == "person" && confidence > 0.6
//	description.contains("戴帽子") || description.contains("武器")
//	count >= 3 && time_since_first < 10000
//	hour < 6 && class_name in ["person", "car"]
//
// 安全:
//
//	cel-go 默认 sandbox 模式, 仅允许白名单变量和函数, 无代码注入风险.
package rule

import (
	"strings"

	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
)

// COCO 80 类常用中文名映射 (用于早期 alarm.event 阶段, VLM 富化前)
var classZhNameMap = map[int]string{
	0:  "人",
	1:  "自行车",
	2:  "汽车",
	3:  "摩托车",
	5:  "公交车",
	7:  "卡车",
	9:  "交通灯",
	11: "停止标志",
	15: "猫",
	16: "狗",
	24: "背包",
	28: "手提箱",
	56: "椅子",
	57: "沙发",
	60: "餐桌",
	67: "餐桌",
}

// ZhClassName 从 class_id 推导 class_zh_name
func ZhClassName(classID int, fallback string) string {
	if z, ok := classZhNameMap[classID]; ok {
		return z
	}
	return fallback
}

// ZhClassNameByName 从 COCO 英文类名反查中文名.
//
// ★ FIX (2026-10-26, bug #class-filter-ignored):
//
//	搜索层 /api/v1/search/query 的 class_names 传的是 COCO **英文名**
//	("person"/"car"/"truck"/"bus"/...), 不是 class_id.
//	原实现误用 ZhClassName(0, en) —— 传 classID=0 恒命中 map[0]="人",
//	导致所有 class 过滤都被翻译成"人", 过滤等于完全失效:
//	  实测 class_names=["truck"] / ["bus"] / ["bicycle"] 都返回同样的
//	  "人 / 汽车" 记录 (见 2026-10-26 联调记录).
//
//	本函数按英文名反查, 查不到时返回 "" 由调用方决定兜底策略.
func ZhClassNameByName(en string) string {
	if en == "" {
		return ""
	}
	// 已是中文 (调用方可能直接传中文) → 原样返回
	if !isASCIIAlpha(en) {
		return en
	}
	key := strings.ToLower(strings.TrimSpace(en))
	if zh, ok := classZhByName[key]; ok {
		return zh
	}
	return ""
}

func isASCIIAlpha(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == ' ' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// classZhByName COCO 英文类名 → 中文名.
//
//	与 classZhNameMap 保持一致 (同一批 COCO 类), 但以英文名为 key.
//	注意: 只收录 classZhNameMap 里已有的类, 避免两处映射漂移.
var classZhByName = map[string]string{
	"person":       "人",
	"bicycle":      "自行车",
	"car":          "汽车",
	"motorcycle":   "摩托车",
	"bus":          "公交车",
	"truck":        "卡车",
	"traffic light": "交通灯",
	"stop sign":    "停止标志",
	"cat":          "猫",
	"dog":          "狗",
	"backpack":     "背包",
	"suitcase":     "手提箱",
	"chair":        "椅子",
	"couch":        "沙发",
	"dining table": "餐桌",
}

// DetectionContextFromAlarmEvent 把 vision-taskd alarm.event 转为 CEL 评估上下文.
//
// 仅用触发告警的第一条 detection (Index 0), 该 detection 是主触发对象.
// 如果 Detections 为空, 使用 Rule.Trigger.ClassIDs[0] 作为 class_id.
func DetectionContextFromAlarmEvent(
	cameraID, streamID string,
	payload *visiontask.AlarmEventPayload,
) *DetectionContext {
	if payload == nil {
		return nil
	}
	ctx := &DetectionContext{
		RuleID:   payload.Rule.RuleID,
		CameraID: cameraID,
		StreamID: streamID,
		// Timestamp 转为秒 (Hub 一致)
		Timestamp: payload.OccurredAtMs / 1000,
	}

	// 取第一条 detection 作为主触发对象
	if len(payload.Detections) > 0 {
		d := payload.Detections[0]
		ctx.ClassID = d.ClassID
		ctx.ClassName = d.ClassName
		ctx.ClassZhName = ZhClassName(d.ClassID, d.ClassName)
		ctx.Confidence = d.Confidence
		if d.BBoxNormalized != nil {
			ctx.BBox = BoundingBox{
				X1: d.BBoxNormalized.X1,
				Y1: d.BBoxNormalized.Y1,
				X2: d.BBoxNormalized.X2,
				Y2: d.BBoxNormalized.Y2,
			}
		}
	} else if len(payload.Trigger.ClassIDs) > 0 {
		// 无 detection 时, 用 Trigger 的 class_id
		ctx.ClassID = payload.Trigger.ClassIDs[0]
		ctx.ClassName = ""
		ctx.ClassZhName = ZhClassName(ctx.ClassID, "")
	}

	return ctx
}

// DetectionContextFromAlarmEnriched 把 vision-taskd alarm.enriched 转为 CEL 评估上下文.
//
// 主要使用 VLM.Description (Chinese) 作为 description 字段, 触发 VLM 条件.
// VLM.Status != "completed" 时返回 nil (无需评估).
func DetectionContextFromAlarmEnriched(
	cameraID, streamID string,
	payload *visiontask.AlarmEnrichedPayload,
) *DetectionContext {
	if payload == nil {
		return nil
	}
	// VLM 未完成时不评估 (无描述内容)
	if payload.VLM.Status != "completed" {
		return nil
	}

	ctx := &DetectionContext{
		RuleID:         payload.Rule.RuleID,
		CameraID:       cameraID,
		StreamID:       streamID,
		Timestamp:      payload.OccurredAtMs / 1000,
		VLMDescription: payload.VLM.Description,
	}
	// 注: CLIPEnriched 只有 Status/Feature/Error, 没有 score 字段
	// CLIP 相似度由 Qdrant 存储 + 搜索时使用, 不在规则评估路径
	return ctx
}
