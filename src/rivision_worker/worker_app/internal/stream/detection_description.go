/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    detection_description.go
 * @Package   :    stream
 * @Brief     :    Detection 的规则化描述生成 (2026-11-03)
 * @Component :    Stream Event Handler
 *------------------------------------------------------------------------------
 */

package stream

import (
	"fmt"
	"strings"

	"github.com/rivision/rivision_worker/worker_app/internal/rule"
)

// buildDetectionDescription 为 detection 行生成**规则化**描述.
//
// ★ 2026-11-03 (bug #detection-description-always-empty):
//
//	问题 (生产实测):
//	  detections 表 1905 万行, description 非空仅 291,155 行 (1.53%),
//	  且这 291K **全部来自 alarm 路径** (alert/engine.go, VLM 富化).
//	  detection 流事件路径 (本函数所在路径) 写的 description **恒为空**.
//
//	后果:
//	  1. detections_fts 的 description 索引在 97% 的行上是空串
//	     ⇒ 该列的倒排索引几乎无内容 ⇒ FTS5 只剩 class_zh_name 一个可用列.
//	  2. RAG 召回的 detection 行无描述 ⇒ 只能回退到 DisplayTitle
//	     ("东门A - 人") ⇒ LLM 拿到的是标题级文本, 无法推理.
//
//	★ 为什么这里**不能**写 VLM 描述 (硬约束):
//
//	visiontask.InferenceDetectionsPayload 的结构是:
//	  Frame / Model / Detections / Tracks
//	—— **没有 VLM 字段**.
//	VLM 描述只存在于 alarm 事件 (payload.VLM.Description).
//	⇒ detection 事件在**类型层面**就拿不到 VLM 描述.
//	  (这不是实现难度问题, 是协议约束.)
//
//	★ 因此本函数生成的是**规则化结构描述**, 它提供什么:
//
//	"检测到人员, 置信度 0.92, 位于画面中部"
//
//	它提供的是**空间与置信度信息** —— 这些是 detection 事件**确实携带**的
//	(BBoxNormalized + Confidence), 而这些信息此前完全没落库.
//
//	★ 它**不**提供什么 (必须诚实):
//
//	动作语义 (徘徊/停留/交谈/闯入) ——
//	  生产实测 detections.description LIKE '%徘徊%' = 0
//	                        LIKE '%停留%' = 0
//	                        LIKE '%门口%' = 0
//	⇒ 动作语义只存在于 Episode 层, 由 Episode 侧的检索补齐.
//	   本函数的收益是**召回与展示质量**, 不是行为语义.
//
//	★ 为什么这仍然有价值:
//
//	1. FTS5 的 description 列从"几乎全空"变为"全部有内容"
//	   ⇒ trigram MATCH 有了可匹配的文本, 且**多词共现**成为可能
//	   (如 "画面中部 人员" 同时命中).
//	2. RAG 的 Content 不再退化为纯标题.
//	3. 存量数据的 schema 已支持, 只需新数据带上 (无需回填 1905 万行).
//
// ★ 关于 class_zh_name 的解析时机:
//
//	sqlite.InsertDetection 内部会调 normalizeDetectionClassZh 回填中文名,
//	但那是**落库时**; 本函数在**落库前**调用 ⇒ 必须自己解析.
//	⇒ 用 rule.ZhClassNameByName (英文名 → 中文名) + class_id 兜底.
//	与 normalizeDetectionClassZh 的优先级保持一致 (name → id), 避免
//	"描述里的类名"与"落库里的类名"不一致.
func buildDetectionDescription(classZhName, className string, classID int,
	confidence float64, bboxX1, bboxY1, bboxX2, bboxY2 float64, hasBBox bool) string {

	name := strings.TrimSpace(classZhName)
	if name == "" {
		name = strings.TrimSpace(rule.ZhClassNameByName(className))
	}
	if name == "" && classID >= 0 {
		name = strings.TrimSpace(rule.ZhClassName(classID, ""))
	}
	if name == "" {
		name = strings.TrimSpace(className)
	}
	if name == "" {
		name = "目标"
	}

	var sb strings.Builder
	sb.WriteString("检测到")
	sb.WriteString(name)

	// 置信度: 只在有效时输出 (避免 "置信度 0" 误导).
	if confidence > 0 {
		fmt.Fprintf(&sb, ", 置信度 %.2f", confidence)
	}

	// 空间位置: 仅在 bbox 有效时输出.
	if hasBBox {
		if region := bboxRegion(bboxX1, bboxY1, bboxX2, bboxY2); region != "" {
			sb.WriteString(", 位于画面")
			sb.WriteString(region)
		}
	}

	return sb.String()
}

// bboxRegion 把归一化 bbox 映射成中文区域描述.
//
// ★ 为什么按**中心点**划分而不是按覆盖面积:
//
//	覆盖面积会把"跨越画面中央的大目标"归到"画面左侧"这类错误区域
//	(框大 ⇒ 覆盖多格), 而用户的心智模型是"这个目标**在哪**".
//	中心点划分与用户心智一致.
//
// ★ 为什么用 3x3 网格 (九宫格):
//
//	3x3 的位置词汇 ("左上"/"中部"/"右下") 是人类描述位置的**通用语言**,
//	足够精确且不会过度碎片化.
//	更细的网格 (如 5x5) 会产生 "左上偏中" 这类不自然的表述,
//	且相邻网格的语义区分度不足.
//
// ★ 边界处理:
//
//	用中心点落在哪一格判定, 并把 [0,1] 闭区间映射到格子索引:
//	  x ∈ [0, 1/3) → 左列;  [1/3, 2/3) → 中列;  [2/3, 1] → 右列.
//	末端取闭区间, 保证 x=1.0 (最右边缘) 不会越界.
func bboxRegion(x1, y1, x2, y2 float64) string {
	cx := (x1 + x2) / 2
	cy := (y1 + y2) / 2

	col := 1 // 0=左 1=中 2=右
	switch {
	case cx < 1.0/3.0:
		col = 0
	case cx < 2.0/3.0:
		col = 1
	default:
		col = 2
	}

	row := 1 // 0=上 1=中 2=下
	switch {
	case cy < 1.0/3.0:
		row = 0
	case cy < 2.0/3.0:
		row = 1
	default:
		row = 2
	}

	colNames := [3]string{"左", "中", "右"}
	rowNames := [3]string{"上", "中", "下"}

	// 中部单独处理: "画面中部" 比 "画面正中" 更自然.
	if row == 1 && col == 1 {
		return "中部"
	}
	// 中列上/下: "画面中上" / "画面中下".
	if col == 1 {
		return "中" + rowNames[row]
	}
	// 侧边中行: "画面左侧" / "画面右侧" (不加"中", 更自然).
	if row == 1 {
		return colNames[col] + "侧"
	}
	return colNames[col] + rowNames[row]
}
