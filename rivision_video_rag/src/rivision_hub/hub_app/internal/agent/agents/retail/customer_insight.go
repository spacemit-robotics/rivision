/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    customer_insight.go
 * @Brief     :    customer_insight Agent - analyzes customer behavior and profiles.
 *                  Part of Week 9-10 ToB Retail scenario (spec.md §17.2).
 *                  Supports 5 actions: profile, preference, segment, heatmap, recommend.
 * @History   :
 *    2026-10-10 Initial: Week 9 Retail Agents
 *------------------------------------------------------------------------------
 */

package retail

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/retail"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// CustomerInsightAgent implements the customer_insight Agent.
type CustomerInsightAgent struct {
	productStore  retail.ProductStore
	customerStore retail.CustomerStore
	matchEngine   *retail.MatchEngine
	searchEngine  *search.Engine
	logger        *slog.Logger
}

// customerInsightValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var customerInsightValidActions = []string{
	"profile", "preference", "segment", "heatmap", "recommend",
}

// NewCustomerInsightAgent creates a new CustomerInsightAgent.
func NewCustomerInsightAgent(
	productStore retail.ProductStore,
	customerStore retail.CustomerStore,
	matchEngine *retail.MatchEngine,
	searchEngine *search.Engine,
) *CustomerInsightAgent {
	return &CustomerInsightAgent{
		productStore:  productStore,
		customerStore: customerStore,
		matchEngine:   matchEngine,
		searchEngine:  searchEngine,
		logger:        slog.Default(),
	}
}

// Name returns the Agent name.
func (a *CustomerInsightAgent) Name() string {
	return "customer_insight"
}

// Description returns the Agent description for LLM decision-making.
func (a *CustomerInsightAgent) Description() string {
	return `客户洞察分析: 基于视频/行为数据生成客户画像、分析偏好、客户分群、
    生成关注热力图、产品推荐。当用户问"这个客户是谁"、"推荐什么产品"、
    "客户分类"、"热力图"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *CustomerInsightAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["profile", "preference", "segment", "heatmap", "recommend"],
                "description": "操作类型: profile=生成客户画像, preference=分析偏好, segment=客户分群, heatmap=关注热力图, recommend=产品推荐"
            },
            "customer_id": {
                "type": "string",
                "description": "客户 ID (profile/preference/recommend 时必填)"
            },
            "customer_phone": {
                "type": "string",
                "description": "客户手机号 (profile 时可选)"
            },
            "camera_id": {
                "type": "string",
                "description": "摄像头 ID (用于获取客流数据)"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            },
            "limit": {
                "type": "integer",
                "default": 10,
                "description": "推荐数量限制"
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the customer insight agent.
func (a *CustomerInsightAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "profile")
		customerID := agentcommon.GetString(args, "customer_id", "")
		customerPhone := agentcommon.GetString(args, "customer_phone", "")
		cameraID := agentcommon.GetString(args, "camera_id", "")
		limit := agentcommon.GetInt(args, "limit", 10)

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Defensive: handle nil stores
		if a.productStore == nil || a.customerStore == nil {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("stores not configured"))
			return
		}

		// Dispatch based on action
		switch action {
		case "profile":
			a.handleProfile(ctx, events, customerID, customerPhone, cameraID, timeStart, timeEnd)
		case "preference":
			a.handlePreference(ctx, events, customerID, cameraID, timeStart, timeEnd)
		case "segment":
			a.handleSegment(ctx, events, cameraID, timeStart, timeEnd)
		case "heatmap":
			a.handleHeatmap(ctx, events, cameraID, timeStart, timeEnd)
		case "recommend":
			a.handleRecommend(ctx, events, customerID, limit)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, customerInsightValidActions)
		}

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// =============================================================================
// Action Handlers
// =============================================================================

// handleProfile generates customer profile from video/behavior data.
func (a *CustomerInsightAgent) handleProfile(ctx context.Context, events chan<- *agent.AgentEvent,
	customerID, customerPhone, cameraID string, timeStart, timeEnd int64) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取客户信息...")

	var customer *retail.Customer
	var err error

	// Try to find customer
	if customerID != "" {
		customer, err = a.customerStore.Get(customerID)
	} else if customerPhone != "" {
		customer, err = a.customerStore.GetByPhone(customerPhone)
	}

	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	if customer == nil {
		// Create new customer profile based on video data
		events <- agent.NewProgressEvent(a.Name(), 40, "生成新客户画像...")

		// Get behavior data from search
		behaviorData := a.getBehaviorData(ctx, cameraID, timeStart, timeEnd)
		customer = a.buildProfileFromBehavior(behaviorData)

		// Save to store
		if err := a.customerStore.Create(customer); err != nil {
			a.logger.Warn("failed to save new customer profile", "error", err)
		}
	} else {
		events <- agent.NewProgressEvent(a.Name(), 50, "分析历史数据...")

		// Update with latest behavior data
		behaviorData := a.getBehaviorData(ctx, cameraID, timeStart, timeEnd)
		customer = a.enrichProfileFromBehavior(customer, behaviorData)
	}

	// Build profile card
	profileCard := a.buildProfileCard(customer)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "customer_profile", profileCard)

	// Send text summary
	text := a.formatProfileSummary(customer)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "画像生成完成")
}

// handlePreference analyzes customer preferences based on dwell time/attention.
func (a *CustomerInsightAgent) handlePreference(ctx context.Context, events chan<- *agent.AgentEvent,
	customerID, cameraID string, timeStart, timeEnd int64) {

	if customerID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("customer_id is required for preference analysis"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取客户数据...")

	customer, err := a.customerStore.Get(customerID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	if customer == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("customer not found"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 40, "分析关注偏好...")

	// Get behavior data
	behaviorData := a.getBehaviorData(ctx, cameraID, timeStart, timeEnd)

	// Analyze preferences
	preferenceData := a.analyzePreferences(customer, behaviorData)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "customer_preference", preferenceData)

	// Send text summary
	text := a.formatPreferenceSummary(customer, preferenceData)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "偏好分析完成")
}

// handleSegment segments customers into groups.
func (a *CustomerInsightAgent) handleSegment(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraID string, timeStart, timeEnd int64) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取客户数据...")

	// Get all customers or filter by camera/time
	var customers []*retail.Customer
	var err error

	if cameraID != "" {
		// Get recent customers seen on this camera
		// In real implementation, this would query video analytics data
		customers, _, err = a.customerStore.List("", 100, 0)
	} else {
		customers, _, err = a.customerStore.List("", 100, 0)
	}

	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 50, "分析客户分群...")

	// Calculate segment distribution
	segmentData := a.analyzeSegments(customers)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "customer_segments", segmentData)

	// Send text summary
	text := a.formatSegmentSummary(segmentData)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "分群分析完成")
}

// handleHeatmap generates an attention heatmap from real detection data.
func (a *CustomerInsightAgent) handleHeatmap(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraID string, timeStart, timeEnd int64) {

	if cameraID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera_id is required for heatmap"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取关注数据...")

	// Default time range: today
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 86400
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// ★ S7 (2026-10-27, bug #heatmap-mock):
	//   修复前: 有无 searchEngine 都返回**硬编码**热点 (入口区/电子产品区/配件区)
	//           和固定高峰时段, 且文本摘要写死 "关注区域: 3个热点".
	//           无论摄像头、时间、有没有数据, 输出完全一样 ——
	//           客户会据此做经营决策, 比"没有功能"更危险.
	//   修复后: 全部来自真实数据 (bbox 空间分布 + 按小时聚合);
	//           无数据时明确说明"无数据", 不再编造.
	builder := NewHeatmapBuilder(a.searchEngine, a.logger)
	hm := builder.Build(ctx, cameraID, timeStart, timeEnd, 5)

	heatmapData := map[string]any{
		"camera_id":          hm.CameraID,
		"time_start":         timeStart,
		"time_end":           timeEnd,
		"hotspots":           hm.Hotspots,
		"peak_hours":         hm.PeakHours,
		"sample_size":        hm.SampleSize,
		"spatial_available":  hm.SpatialAvailable,
		"temporal_available": hm.TemporalAvailable,
		"source":             "detections", // 明确数据来源, 前端可显示
	}
	if hm.Note != "" {
		heatmapData["note"] = hm.Note
	}

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "attention_heatmap", heatmapData)

	// Send text summary —— 用真实统计结果, 不再硬编码 "3个热点".
	events <- agent.NewTextDelta(a.Name(), formatHeatmapSummary(hm))

	events <- agent.NewProgressEvent(a.Name(), 100, "热力图生成完成")
}

// formatHeatmapSummary renders a truthful textual summary of the heatmap.
//
// ★ 原则: 有多少数据说多少话. 无数据时明确说明, 绝不编造.
func formatHeatmapSummary(hm *Heatmap) string {
	var b strings.Builder
	b.WriteString("📊 关注热力图\n\n")
	b.WriteString(fmt.Sprintf("摄像头: %s\n", hm.CameraID))

	if hm.SpatialAvailable && len(hm.Hotspots) > 0 {
		b.WriteString(fmt.Sprintf("样本量: %d 个目标（人）\n", hm.SampleSize))
		b.WriteString(fmt.Sprintf("关注区域: %d 个热点\n", len(hm.Hotspots)))
		for i, h := range hm.Hotspots {
			if i >= 3 {
				break
			}
			b.WriteString(fmt.Sprintf("  %d. %s — 占比 %.1f%%（%d 次）\n",
				i+1, h.Label, h.Intensity*100, h.Count))
		}
	} else {
		b.WriteString("关注区域: 暂无空间数据\n")
	}

	if hm.TemporalAvailable && len(hm.PeakHours) > 0 {
		// ★ S-E (2026-10-28): 修复口径不一致后, 时间维度与空间维度同源 (都只数 person).
		//   但仍要标明"按小时" —— 否则用户可能以为 peak count 是"空间样本量"的总和.
		b.WriteString("高峰时段 (按小时, 同为「人」类检测): ")
		for i, h := range hm.PeakHours {
			if i >= 3 {
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(fmt.Sprintf("%s（%d 次）", h.Hour, h.Count))
		}
		b.WriteString("\n")
	} else {
		b.WriteString("高峰时段: 暂无时间分布数据\n")
	}

	if hm.Note != "" {
		b.WriteString("说明: " + hm.Note + "\n")
	}
	return b.String()
}

// handleRecommend recommends products based on customer profile.
func (a *CustomerInsightAgent) handleRecommend(ctx context.Context, events chan<- *agent.AgentEvent,
	customerID string, limit int) {

	if customerID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("customer_id is required for recommend"))
		return
	}

	if a.matchEngine == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("match engine not available"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取客户信息...")

	customer, err := a.customerStore.Get(customerID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	if customer == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("customer not found"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 50, "生成产品推荐...")

	// Get recommendations
	recommendations, err := a.matchEngine.MatchForCustomer(customer, limit)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	// Build recommendation card
	recommendData := a.buildRecommendData(customer, recommendations)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "product_recommendation", recommendData)

	// Send text summary
	text := a.formatRecommendSummary(customer, recommendations)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "推荐完成")
}

// =============================================================================
// Helper Functions
// =============================================================================

// getBehaviorData retrieves behavior data from real detection analytics.
//
// ★ S8 (2026-10-28, bug #behavior-mock) 修复记录:
//
//	修复前: 本函数**无条件**返回硬编码数据:
//	          dwell_time = 120 (写死 2 分钟)
//	          attention_zones = ["电子产品区", "配件区"] (写死)
//	          visit_count = 1
//	        无论哪个摄像头、哪个时段、有没有数据, 输出完全一样.
//
//	危害 (比"没有功能"更严重):
//	  这些数据经 buildProfileFromBehavior / enrichProfileFromBehavior 直接
//	  写入客户画像 → Preferences / Tags / VisitCount / Segment,
//	  并出现在 profile / preference / segment / recommend 四个用户可见输出中.
//	  客户会据此判断"这位顾客偏好电子产品", 而事实是系统编造的.
//	  与 F16 (mock 热力图) 同类: 输出看似合理, 实则与真实数据无关.
//
//	修复后: 全部来自真实检测数据 (与 HeatmapBuilder 同源, 保证口径一致).
//	  从热力图热点推导关注区域标签 (真实 bbox 空间分布);
//	  从聚合计数推导到访量;
//	  无数据时返回空值 + data_available=false, 由上层如实告知, **不编造**.
func (a *CustomerInsightAgent) getBehaviorData(ctx context.Context, cameraID string, timeStart, timeEnd int64) map[string]any {
	if a.searchEngine == nil {
		return map[string]any{"data_available": false, "reason": "搜索服务不可用"}
	}

	// 复用 HeatmapBuilder: 空间热点 + 时间聚合都来自真实 detections,
	// 且只数 person, 与热力图卡片口径完全一致 (避免两处数字打架).
	builder := NewHeatmapBuilder(a.searchEngine, a.logger)
	hm := builder.Build(ctx, cameraID, timeStart, timeEnd, 5)

	if !hm.SpatialAvailable && !hm.TemporalAvailable {
		return map[string]any{
			"data_available": false,
			"reason":         hm.Note,
		}
	}

	// 关注区域: 直接取真实热点的人类可读标签 (按强度降序, 已由 Build 排序).
	// 不用"电子产品区"这类臆造名称 —— 真实数据只能给出空间位置,
	// 给不出货架语义. 位置标签是系统真能证明的事实.
	zones := make([]string, 0, len(hm.Hotspots))
	for _, h := range hm.Hotspots {
		if h.Label != "" {
			zones = append(zones, h.Label)
		}
	}

	// 到访量: 用真实时间聚合的总计数 (只数 person, 与空间维度同源).
	visitCount := 0
	for _, h := range hm.PeakHours {
		visitCount += h.Count
	}

	return map[string]any{
		"data_available":  true,
		"camera_id":       cameraID,
		"attention_zones": zones,         // 真实空间热点位置
		"sample_size":     hm.SampleSize, // 参与空间统计的真实检测数
		"visit_count":     visitCount,    // 真实时间聚合计数
		// 平均停留时长需要 track_id 关联同一目标的首末帧, 当前检测表无此字段
		// ⇒ 明确标记不可用, 而不是填一个 120 秒的假值.
		"dwell_time_available": false,
	}
}

// buildProfileFromBehavior builds a new customer profile from behavior data.
//
// ★ S8 (2026-10-28): 只采用**真实存在**的行为字段. 无数据时保持空白画像,
// 不再用假 dwell_time/固定区域编造 "深度关注" 标签.
func (a *CustomerInsightAgent) buildProfileFromBehavior(behavior map[string]any) *retail.Customer {
	customer := &retail.Customer{
		Name:      "访客",
		Segment:   retail.SegmentNew,
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
	}

	if !behaviorDataAvailable(behavior) {
		return customer
	}

	// 深度关注: 需要真实停留时长. 当前检测表无 track_id ⇒ 恒不可用,
	// 故不再打该标签 (而非用编造的 120 秒触发).
	if dwellTime, ok := behavior["dwell_time"].(int); ok && dwellTime > 300 {
		customer.Tags = append(customer.Tags, "深度关注")
	}

	if zones, ok := behavior["attention_zones"].([]string); ok {
		customer.Preferences = append(customer.Preferences, zones...)
	}

	return customer
}

// behaviorDataAvailable reports whether behavior data came from real detections.
func behaviorDataAvailable(behavior map[string]any) bool {
	v, ok := behavior["data_available"].(bool)
	return ok && v
}

// enrichProfileFromBehavior enriches existing customer with behavior data.
//
// ★ S8 (2026-10-28): 无真实数据时**不**修改画像 (原实现会把写死的
// visit_count=1 累加进去, 使到访数凭空增长).
func (a *CustomerInsightAgent) enrichProfileFromBehavior(customer *retail.Customer, behavior map[string]any) *retail.Customer {
	if !behaviorDataAvailable(behavior) {
		customer.UpdatedAt = time.Now().Unix()
		return customer
	}

	// Update visit count (真实聚合计数)
	if vc, ok := behavior["visit_count"].(int); ok && vc > 0 {
		customer.VisitCount += vc
	}

	// Add preferences (真实空间热点)
	if zones, ok := behavior["attention_zones"].([]string); ok {
		for _, zone := range zones {
			if !agentcommon.ContainsString(customer.Preferences, zone) {
				customer.Preferences = append(customer.Preferences, zone)
			}
		}
	}

	// Update last visit
	customer.LastVisitAt = time.Now().Unix()
	customer.UpdatedAt = time.Now().Unix()

	// Update segment
	newSegment := retail.CalculateSegment(customer.TotalSpent, customer.VisitCount)
	if newSegment != customer.Segment {
		customer.Segment = newSegment
	}

	return customer
}

// buildProfileCard builds customer profile card data.
func (a *CustomerInsightAgent) buildProfileCard(customer *retail.Customer) map[string]any {
	card := map[string]any{
		"customer_id":    customer.ID,
		"name":           customer.Name,
		"age":            customer.Age,
		"gender":         customer.Gender,
		"segment":        customer.Segment,
		"segment_label":  getSegmentLabel(customer.Segment),
		"preferences":    customer.Preferences,
		"total_spent":    customer.TotalSpent,
		"visit_count":    customer.VisitCount,
		"last_visit":     agentcommon.FormatTimestamp(customer.LastVisitAt),
		"tags":           customer.Tags,
		"purchase_count": len(customer.PurchaseHistory),
	}

	// Add recent purchases
	if len(customer.PurchaseHistory) > 0 {
		var recentPurchases []map[string]any
		count := 3
		if len(customer.PurchaseHistory) < count {
			count = len(customer.PurchaseHistory)
		}
		for i := 0; i < count; i++ {
			record := customer.PurchaseHistory[len(customer.PurchaseHistory)-1-i]
			recentPurchases = append(recentPurchases, map[string]any{
				"product_name": record.ProductName,
				"amount":       record.Amount,
				"timestamp":    agentcommon.FormatTimestamp(record.Timestamp),
			})
		}
		card["recent_purchases"] = recentPurchases
	}

	return card
}

// formatProfileSummary formats customer profile summary text.
func (a *CustomerInsightAgent) formatProfileSummary(customer *retail.Customer) string {
	segmentEmoji := map[retail.CustomerSegment]string{
		retail.SegmentVIP:     "👑",
		retail.SegmentRegular: "⭐",
		retail.SegmentNew:     "🆕",
		retail.SegmentPassive: "💤",
	}

	emoji := segmentEmoji[customer.Segment]
	if emoji == "" {
		emoji = "👤"
	}

	text := fmt.Sprintf("👤 客户画像\n\n")
	text += fmt.Sprintf("姓名: %s\n", customer.Name)
	text += fmt.Sprintf("等级: %s %s\n", emoji, getSegmentLabel(customer.Segment))
	text += fmt.Sprintf("累计消费: ¥%.2f\n", customer.TotalSpent)
	text += fmt.Sprintf("到店次数: %d\n", customer.VisitCount)
	text += fmt.Sprintf("购买次数: %d\n", len(customer.PurchaseHistory))

	if len(customer.Preferences) > 0 {
		text += fmt.Sprintf("偏好: %s\n", agentcommon.JoinStrings(customer.Preferences, ", "))
	}

	if len(customer.Tags) > 0 {
		text += fmt.Sprintf("标签: %s\n", agentcommon.JoinStrings(customer.Tags, ", "))
	}

	return text
}

// analyzePreferences analyzes customer preferences from behavior data.
func (a *CustomerInsightAgent) analyzePreferences(customer *retail.Customer, behavior map[string]any) map[string]any {
	result := map[string]any{
		"customer_id":    customer.ID,
		"explicit_prefs": customer.Preferences,
		"implicit_prefs": []string{},
		"interest_score": 0.0,
		// ★ S8 (2026-10-28): 如实标注停留时长是否可得.
		//   原实现写死 dwell_time=120 并据此算出 interest_score=0.2,
		//   让"兴趣度 0.2"看起来像真实测量结果. 实际检测表无 track_id,
		//   无法把同一目标的帧关联起来算停留时长 ⇒ 明确不可得.
		"dwell_time_available": false,
	}

	// 兴趣度只能基于真实可得的信号.
	// 目前可得的真实信号是"该时段该摄像头的实际目标检测数"(聚合计数),
	// 用作关注强度的代理指标; 停留时长不可得, 故不再参与计算.
	if behaviorDataAvailable(behavior) {
		if vc, ok := behavior["visit_count"].(int); ok && vc > 0 {
			// 以 100 次检测为饱和点归一化, 上限 1.0.
			score := float64(vc) / 100.0
			if score > 1.0 {
				score = 1.0
			}
			result["interest_score"] = score
			result["interest_basis"] = "detection_count"
		}
	} else {
		result["interest_basis"] = "unavailable"
		if reason, ok := behavior["reason"].(string); ok {
			result["note"] = reason
		}
	}

	// 隐式偏好: 真实空间热点位置 (非臆造货架语义).
	if zones, ok := behavior["attention_zones"].([]string); ok && len(zones) > 0 {
		result["implicit_prefs"] = zones
	}

	// Historical preferences from purchase
	historicalPrefs := a.extractHistoricalPreferences(customer)
	result["historical_prefs"] = historicalPrefs

	return result
}

// formatPreferenceSummary formats preference analysis summary.
func (a *CustomerInsightAgent) formatPreferenceSummary(customer *retail.Customer, prefs map[string]any) string {
	text := fmt.Sprintf("🎯 客户偏好分析\n\n")
	text += fmt.Sprintf("客户: %s\n", customer.Name)

	if explicit, ok := prefs["explicit_prefs"].([]string); ok && len(explicit) > 0 {
		text += fmt.Sprintf("显性偏好: %s\n", agentcommon.JoinStrings(explicit, ", "))
	}

	if implicit, ok := prefs["implicit_prefs"].([]string); ok && len(implicit) > 0 {
		text += fmt.Sprintf("关注区域: %s\n", agentcommon.JoinStrings(implicit, ", "))
	}

	if score, ok := prefs["interest_score"].(float64); ok {
		// ★ S8 (2026-10-28): 无真实数据时**不显示** "兴趣指数 0%" ——
		//   0% 会被读成"该客户完全不感兴趣", 而真实含义是"没有数据".
		//   这两种含义必须区分开, 否则用户会得出反向结论.
		if basis, _ := prefs["interest_basis"].(string); basis == "unavailable" {
			text += fmt.Sprintf("兴趣指数: 无数据\n")
		} else {
			text += fmt.Sprintf("兴趣指数: %.0f%%\n", score*100)
		}
	}

	return text
}

// analyzeSegments analyzes customer segment distribution.
func (a *CustomerInsightAgent) analyzeSegments(customers []*retail.Customer) map[string]any {
	segmentCounts := map[retail.CustomerSegment]int{
		retail.SegmentVIP:     0,
		retail.SegmentRegular: 0,
		retail.SegmentNew:     0,
		retail.SegmentPassive: 0,
	}

	var totalSpent float64
	for _, c := range customers {
		segmentCounts[c.Segment]++
		totalSpent += c.TotalSpent
	}

	total := len(customers)
	result := map[string]any{
		"total_customers": total,
		"segments":        []map[string]any{},
		"total_spent":     totalSpent,
	}

	var segmentList []map[string]any
	for seg, count := range segmentCounts {
		percentage := 0.0
		if total > 0 {
			percentage = float64(count) / float64(total) * 100
		}
		segmentList = append(segmentList, map[string]any{
			"segment":    seg,
			"label":      getSegmentLabel(seg),
			"count":      count,
			"percentage": percentage,
		})
	}
	result["segments"] = segmentList

	return result
}

// formatSegmentSummary formats segment summary.
func (a *CustomerInsightAgent) formatSegmentSummary(segments map[string]any) string {
	text := fmt.Sprintf("📊 客户分群统计\n\n")

	if segList, ok := segments["segments"].([]map[string]any); ok {
		for _, seg := range segList {
			emoji := map[retail.CustomerSegment]string{
				retail.SegmentVIP:     "👑",
				retail.SegmentRegular: "⭐",
				retail.SegmentNew:     "🆕",
				retail.SegmentPassive: "💤",
			}
			segName := retail.CustomerSegment("")
			if s, ok := seg["segment"].(retail.CustomerSegment); ok {
				segName = s
			}
			emojiStr := emoji[segName]
			if emojiStr == "" {
				emojiStr = "👤"
			}

			text += fmt.Sprintf("%s %s: %d人 (%.1f%%)\n",
				emojiStr, seg["label"], seg["count"], seg["percentage"])
		}
	}

	text += fmt.Sprintf("\n总计: %d 位客户", segments["total_customers"])

	return text
}

// buildRecommendData builds product recommendation card data.
func (a *CustomerInsightAgent) buildRecommendData(customer *retail.Customer, recommendations []retail.MatchScore) map[string]any {
	var products []map[string]any
	for _, rec := range recommendations {
		products = append(products, map[string]any{
			"product_id": rec.Product.ID,
			"name":       rec.Product.Name,
			"category":   rec.Product.Category,
			"price":      rec.Product.Price,
			"image_url":  rec.Product.ImageURL,
			"score":      rec.Score,
			"reasons":    rec.Reasons,
			"match_type": rec.MatchType,
		})
	}

	return map[string]any{
		"customer_id":     customer.ID,
		"customer_name":   customer.Name,
		"segment":         customer.Segment,
		"recommendations": products,
		"total":           len(products),
	}
}

// formatRecommendSummary formats recommendation summary.
func (a *CustomerInsightAgent) formatRecommendSummary(customer *retail.Customer, recommendations []retail.MatchScore) string {
	text := fmt.Sprintf("🛍️ 产品推荐\n\n")
	text += fmt.Sprintf("为 %s 推荐 %d 件商品:\n\n", customer.Name, len(recommendations))

	for i, rec := range recommendations {
		if i >= 5 {
			text += "...\n"
			break
		}
		text += fmt.Sprintf("• %s (%s) ¥%.2f\n", rec.Product.Name, rec.Product.Category, rec.Product.Price)
		if len(rec.Reasons) > 0 {
			text += fmt.Sprintf("  💡 %s\n", rec.Reasons[0])
		}
	}

	return text
}

// extractHistoricalPreferences extracts preferences from purchase history.
func (a *CustomerInsightAgent) extractHistoricalPreferences(customer *retail.Customer) []string {
	// This would analyze purchase history to find patterns
	// For now, return explicit preferences
	return customer.Preferences
}

// =============================================================================
// Utility Functions
// =============================================================================

// getSegmentLabel returns Chinese label for segment.
func getSegmentLabel(segment retail.CustomerSegment) string {
	labels := map[retail.CustomerSegment]string{
		retail.SegmentVIP:     "VIP客户",
		retail.SegmentRegular: "普通客户",
		retail.SegmentNew:     "新客户",
		retail.SegmentPassive: "沉默客户",
	}
	return labels[segment]
}
