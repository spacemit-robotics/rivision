/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    sales_coach.go
 * @Brief     :    sales_coach Agent - guides sales staff through sales process.
 *                  Part of Week 9-10 ToB Retail scenario (spec.md §17.2).
 *                  Supports 6 stages: greeting, discovery, presentation, handling_objection, closing, follow_up.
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

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/retail"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// SalesStage defines the sales process stages.
type SalesStage string

const (
	StageGreeting          SalesStage = "greeting"
	StageDiscovery         SalesStage = "discovery"
	StagePresentation      SalesStage = "presentation"
	StageHandlingObjection SalesStage = "handling_objection"
	StageClosing           SalesStage = "closing"
	StageFollowUp          SalesStage = "follow_up"
)

// SalesCoachAgent implements the sales_coach Agent.
type SalesCoachAgent struct {
	llmMgr        llm.LLMManager
	productStore  retail.ProductStore
	customerStore retail.CustomerStore
	matchEngine   *retail.MatchEngine
	logger        *slog.Logger
}

// NewSalesCoachAgent creates a new SalesCoachAgent.
func NewSalesCoachAgent(
	llmMgr llm.LLMManager,
	productStore retail.ProductStore,
	customerStore retail.CustomerStore,
	matchEngine *retail.MatchEngine,
) *SalesCoachAgent {
	return &SalesCoachAgent{
		llmMgr:        llmMgr,
		productStore:  productStore,
		customerStore: customerStore,
		matchEngine:   matchEngine,
		logger:        slog.Default(),
	}
}

// Name returns the Agent name.
func (a *SalesCoachAgent) Name() string {
	return "sales_coach"
}

// Description returns the Agent description for LLM decision-making.
func (a *SalesCoachAgent) Description() string {
	return `销售教练: 指导销售人员完成销售全流程（迎宾、需求发现、产品展示、处理异议、成交、跟进）。
    当用户问"怎么接待客户"、"如何挖掘需求"、"怎么处理客户异议"、"如何成交"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *SalesCoachAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "stage": {
                "type": "string",
                "enum": ["greeting", "discovery", "presentation", "handling_objection", "closing", "follow_up"],
                "description": "销售阶段: greeting=迎宾, discovery=需求发现, presentation=产品展示, handling_objection=处理异议, closing=成交, follow_up=跟进"
            },
            "customer_id": {
                "type": "string",
                "description": "客户 ID (可选，用于个性化建议)"
            },
            "product_id": {
                "type": "string",
                "description": "产品 ID (可选，用于针对性建议)"
            },
            "customer_segment": {
                "type": "string",
                "enum": ["VIP", "Regular", "New", "Passive"],
                "description": "客户类型 (VIP/普通/新/沉默)"
            },
            "context": {
                "type": "string",
                "description": "当前情境描述"
            }
        },
        "required": ["stage"]
    }`)
}

// Run executes the sales coach agent.
func (a *SalesCoachAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				events <- &agent.AgentEvent{
					Type:    agent.EventError,
					Payload: map[string]any{"panic": fmt.Sprint(r)},
				}
			}
			close(events)
		}()

		// Extract arguments
		stage := agentcommon.GetString(args, "stage", "greeting")
		customerID := agentcommon.GetString(args, "customer_id", "")
		productID := agentcommon.GetString(args, "product_id", "")
		customerSegment := agentcommon.GetString(args, "customer_segment", "")
		context := agentcommon.GetString(args, "context", "")

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Defensive: handle nil stores
		if a.productStore == nil || a.customerStore == nil {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("stores not configured"))
			return
		}

		// Get customer info if available
		var customer *retail.Customer
		if customerID != "" {
			customer, _ = a.customerStore.Get(customerID)
		}

		// Get product info if available
		var product *retail.Product
		if productID != "" {
			product, _ = a.productStore.Get(productID)
		}

		// Build context for coaching
		coachContext := a.buildCoachContext(customer, product, customerSegment, context)

		// Dispatch based on stage
		switch SalesStage(stage) {
		case StageGreeting:
			a.handleGreeting(ctx, events, coachContext)
		case StageDiscovery:
			a.handleDiscovery(ctx, events, coachContext)
		case StagePresentation:
			a.handlePresentation(ctx, events, coachContext)
		case StageHandlingObjection:
			a.handleHandlingObjection(ctx, events, coachContext)
		case StageClosing:
			a.handleClosing(ctx, events, coachContext)
		case StageFollowUp:
			a.handleFollowUp(ctx, events, coachContext)
		default:
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("unknown stage: %s", stage))
		}

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// =============================================================================
// Coach Context
// =============================================================================

// coachContext holds context for sales coaching.
type coachContext struct {
	Customer        *retail.Customer
	Product         *retail.Product
	CustomerSegment string
	Context         string
	Stage           SalesStage
}

// buildCoachContext builds coaching context from parameters.
func (a *SalesCoachAgent) buildCoachContext(customer *retail.Customer, product *retail.Product,
	customerSegment, context string) *coachContext {

	segment := customerSegment
	if segment == "" && customer != nil {
		segment = string(customer.Segment)
	}

	return &coachContext{
		Customer:        customer,
		Product:         product,
		CustomerSegment: segment,
		Context:         context,
	}
}

// =============================================================================
// Stage Handlers
// =============================================================================

// handleGreeting handles the greeting stage.
func (a *SalesCoachAgent) handleGreeting(ctx context.Context, events chan<- *agent.AgentEvent,
	c *coachContext) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在生成迎宾建议...")

	// Build greeting tips
	greetingData := a.buildGreetingTips(c)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "sales_coach_stage", map[string]any{
		"stage":      StageGreeting,
		"stage_name": "迎宾接待",
		"data":       greetingData,
	})

	// Send text summary
	text := a.formatGreetingText(c)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "迎宾建议生成完成")
}

// handleDiscovery handles the discovery stage.
func (a *SalesCoachAgent) handleDiscovery(ctx context.Context, events chan<- *agent.AgentEvent,
	c *coachContext) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在生成需求发现建议...")

	// Build discovery questions
	discoveryData := a.buildDiscoveryQuestions(c)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "sales_coach_stage", map[string]any{
		"stage":      StageDiscovery,
		"stage_name": "需求发现",
		"data":       discoveryData,
	})

	// Send text summary
	text := a.formatDiscoveryText(c)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "需求发现建议生成完成")
}

// handlePresentation handles the presentation stage.
func (a *SalesCoachAgent) handlePresentation(ctx context.Context, events chan<- *agent.AgentEvent,
	c *coachContext) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在生成产品展示建议...")

	// Build presentation tips
	presentationData := a.buildPresentationTips(c)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "sales_coach_stage", map[string]any{
		"stage":      StagePresentation,
		"stage_name": "产品展示",
		"data":       presentationData,
	})

	// Send text summary
	text := a.formatPresentationText(c)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "产品展示建议生成完成")
}

// handleHandlingObjection handles the handling_objection stage.
func (a *SalesCoachAgent) handleHandlingObjection(ctx context.Context, events chan<- *agent.AgentEvent,
	c *coachContext) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在生成处理异议建议...")

	// Build objection handling tips
	objectionData := a.buildObjectionHandling(c)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "sales_coach_stage", map[string]any{
		"stage":      StageHandlingObjection,
		"stage_name": "处理异议",
		"data":       objectionData,
	})

	// Send text summary
	text := a.formatObjectionText(c)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "处理异议建议生成完成")
}

// handleClosing handles the closing stage.
func (a *SalesCoachAgent) handleClosing(ctx context.Context, events chan<- *agent.AgentEvent,
	c *coachContext) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在生成成交建议...")

	// Build closing techniques
	closingData := a.buildClosingTips(c)

	// Send data event
	dataEv := agent.NewDataEvent(a.Name(), "sales_coach_stage", map[string]any{
		"stage":      StageClosing,
		"stage_name": "成交",
		"data":       closingData,
	})
	events <- dataEv

	// Send text summary
	text := a.formatClosingText(c)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "成交建议生成完成")
}

// handleFollowUp handles the follow_up stage.
func (a *SalesCoachAgent) handleFollowUp(ctx context.Context, events chan<- *agent.AgentEvent,
	c *coachContext) {

	events <- agent.NewProgressEvent(a.Name(), 20, "正在生成跟进建议...")

	// Build follow-up tips
	followUpData := a.buildFollowUpTips(c)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "sales_coach_stage", map[string]any{
		"stage":      StageFollowUp,
		"stage_name": "跟进",
		"data":       followUpData,
	})

	// Send text summary
	text := a.formatFollowUpText(c)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "跟进建议生成完成")
}

// =============================================================================
// Stage Data Builders
// =============================================================================

// buildGreetingTips builds greeting stage tips.
func (a *SalesCoachAgent) buildGreetingTips(c *coachContext) map[string]any {
	tips := []string{
		"保持微笑，给客户留下良好的第一印象",
		"使用标准的问候语，如「您好，欢迎光临」",
		"观察客户的眼神和步伐，判断客户意向",
		"为VIP客户提供专属服务",
		"保持适度距离，不要给客户压力",
	}

	scripts := []string{
		"「您好，欢迎光临！请问有什么可以帮您？」",
		"「您好，看您今天气色真好，是来看新品吗？」",
		"「欢迎光临，请问我能为您推荐什么？」",
	}

	return map[string]any{
		"tips":    tips,
		"scripts": scripts,
		"warnings": []string{
			"不要过于热情，让客户感到压力",
			"不要在客户刚进店时立即推销",
			"不要盯着客户看",
		},
	}
}

// buildDiscoveryQuestions builds discovery stage questions.
func (a *SalesCoachAgent) buildDiscoveryQuestions(c *coachContext) map[string]any {
	// Questions based on customer segment
	questions := []map[string]any{
		{
			"question": "您今天想看什么类型的产品？",
			"purpose":  "了解客户基本需求",
		},
		{
			"question": "您之前有了解过我们的产品吗？",
			"purpose":  "判断客户认知程度",
		},
		{
			"question": "您主要是自己使用还是送人？",
			"purpose":  "了解购买用途",
		},
		{
			"question": "您对品牌有偏好吗？",
			"purpose":  "了解品牌偏好",
		},
		{
			"question": "您大概的预算范围是多少？",
			"purpose":  "了解消费能力",
		},
	}

	// Add specific questions for VIP
	if c.CustomerSegment == "VIP" {
		questions = append(questions, map[string]any{
			"question": "您是我们的VIP客户，请问有什么特别需要我为您准备的？",
			"purpose":  "表达VIP专属关怀",
		})
	}

	return map[string]any{
		"questions": questions,
		"tips": []string{
			"多听少说，让客户多表达",
			"注意观察客户的肢体语言",
			"适时点头表示理解",
			"避免引导性问题",
		},
	}
}

// buildPresentationTips builds presentation stage tips.
func (a *SalesCoachAgent) buildPresentationTips(c *coachContext) map[string]any {
	tips := []string{
		"先介绍产品核心卖点，而非功能列表",
		"用客户能理解的语言解释专业术语",
		"让客户亲自体验产品",
		"对比展示，突出产品优势",
		"注意控制介绍时间，不宜过长",
	}

	scripts := []string{
		"「这款手机最大的特点是它的拍照功能，我们来看看实际效果...」",
		"「和上一代相比，这款在性能上提升了30%，但价格只增加了10%...」",
		"「我帮您打开体验一下，您感受一下手感...」",
	}

	return map[string]any{
		"tips":    tips,
		"scripts": scripts,
		"features_to_highlight": []string{
			"核心卖点（1-2个）",
			"与竞品的差异化优势",
			"用户评价和口碑",
			"售后服务保障",
		},
	}
}

// buildObjectionHandling builds objection handling tips.
func (a *SalesCoachAgent) buildObjectionHandling(c *coachContext) map[string]any {
	objections := []map[string]any{
		{
			"objection": "太贵了",
			"responses": []string{"价格已经是优惠价了", "我们可以分期付款", "这款性价比很高"},
			"technique": "转移焦点到价值和品质",
		},
		{
			"objection": "我再考虑一下",
			"responses": []string{"好的，请问您还有哪些顾虑？", "我们可以先预留库存", "有什么问题我可以帮您解答？"},
			"technique": "了解真实顾虑，对症下药",
		},
		{
			"objection": "我想再看看别家",
			"responses": []string{"好的，多比较是应该的", "我们提供全网最低价保障", "您可以先了解一下我们的服务"},
			"technique": "不贬低竞品，强调自身优势",
		},
		{
			"objection": "不需要",
			"responses": []string{"好的，那您先随便看看", "有什么需要随时叫我", "您对什么类型的产品感兴趣？"},
			"technique": "保持友好态度，不强推销",
		},
	}

	return map[string]any{
		"objections": objections,
		"general_tips": []string{
			"保持冷静，不要反驳客户",
			"认同客户的感受",
			"了解异议背后的真实原因",
			"提供解决方案而非争论",
		},
	}
}

// buildClosingTips builds closing stage tips.
func (a *SalesCoachAgent) buildClosingTips(c *coachContext) map[string]any {
	techniques := []map[string]any{
		{
			"name":         "直接成交法",
			"description":  "当客户表现出购买意向时直接提出成交",
			"script":       "「好的，我现在就帮您下单？」",
			"suitable_for": "VIP客户、高意向客户",
		},
		{
			"name":         "假设成交法",
			"description":  "假设客户已经决定购买，询问细节",
			"script":       "「您是现金还是刷卡？」",
			"suitable_for": "中等意向客户",
		},
		{
			"name":         "紧迫感成交法",
			"description":  "制造购买紧迫感",
			"script":       "「这款今天活动就结束了，要帮您保留吗？」",
			"suitable_for": "犹豫不决的客户",
		},
		{
			"name":         "优惠成交法",
			"description":  "提供额外优惠促成成交",
			"script":       "「如果您今天下单，我可以申请一个额外赠品」",
			"suitable_for": "价格敏感型客户",
		},
	}

	return map[string]any{
		"techniques": techniques,
		"signs_of_readiness": []string{
			"点头表示认同",
			"询问售后问题",
			"询问价格细节",
			"主动触摸产品",
		},
	}
}

// buildFollowUpTips builds follow-up stage tips.
func (a *SalesCoachAgent) buildFollowUpTips(c *coachContext) map[string]any {
	tips := []string{
		"主动添加客户微信",
		"发送产品使用教程",
		"定期回访，了解使用情况",
		"推送相关产品优惠信息",
		"邀请参加会员活动",
	}

	templates := []string{
		"「您好，我是今天为您服务的销售小王，这是我的名片，有问题随时联系我。」",
		"「张先生，您好，上次您买的手机用得还习惯吗？有什么问题随时问我。」",
		"「您好，我们下周有会员专享活动，邀请您参加...」",
	}

	return map[string]any{
		"tips":      tips,
		"templates": templates,
		"follow_up_schedule": map[string]int{
			"购买当天":   1,
			"购买后3天":  3,
			"购买后7天":  7,
			"购买后30天": 30,
			"节假日问候":  0, // 0 means as needed
		},
	}
}

// =============================================================================
// Text Formatters
// =============================================================================

// formatGreetingText formats greeting stage text.
func (a *SalesCoachAgent) formatGreetingText(c *coachContext) string {
	text := "🎯 迎宾接待建议\n\n"

	if c.CustomerSegment == "VIP" {
		text += "👑 VIP客户专属迎宾:\n"
		text += "• 提供专属服务通道\n"
		text += "• 使用尊称，如「张总」「王女士」\n"
		text += "• 表达感谢：「感谢您一直对我们的支持」\n\n"
	}

	text += "📝 推荐话术:\n"
	text += "• 「您好，欢迎光临！请问有什么可以帮您？」\n"
	text += "• 「您好，看您今天气色真好，是来看新品吗？」\n\n"

	text += "⚠️ 注意事项:\n"
	text += "• 保持微笑，给客户良好第一印象\n"
	text += "• 不要过于热情，让客户感到压力\n"
	text += "• 观察客户，判断意向程度\n"

	return text
}

// formatDiscoveryText formats discovery stage text.
func (a *SalesCoachAgent) formatDiscoveryText(c *coachContext) string {
	text := "🔍 需求发现建议\n\n"

	text += "💬 关键问题:\n"
	text += "• 「您今天想看什么类型的产品？」\n"
	text += "• 「您之前有了解过我们的产品吗？」\n"
	text += "• 「您主要是自己使用还是送人？」\n"
	text += "• 「您大概的预算范围是多少？」\n\n"

	text += "💡 技巧:\n"
	text += "• 多听少说，让客户多表达\n"
	text += "• 注意观察客户的肢体语言\n"
	text += "• 适时点头表示理解\n"

	return text
}

// formatPresentationText formats presentation stage text.
func (a *SalesCoachAgent) formatPresentationText(c *coachContext) string {
	text := "✨ 产品展示建议\n\n"

	text += "📋 展示要点:\n"
	text += "• 先介绍产品核心卖点\n"
	text += "• 用客户能理解的语言\n"
	text += "• 让客户亲自体验产品\n\n"

	text += "💬 推荐话术:\n"
	text += "• 「这款手机最大的特点是...」\n"
	text += "• 「和上一代相比，在...方面提升了...」\n"

	return text
}

// formatObjectionText formats objection handling stage text.
func (a *SalesCoachAgent) formatObjectionText(c *coachContext) string {
	text := "💪 处理异议建议\n\n"

	text += "❓ 常见异议及应对:\n\n"

	text += "「太贵了」\n"
	text += "• 认同：「是的，价格确实不便宜」\n"
	text += "• 转移：「但这款的品质和使用体验是同价位最好的」\n"
	text += "• 方案：「我们可以提供分期付款」\n\n"

	text += "「我再考虑一下」\n"
	text += "• 了解：「好的，请问您还有哪些顾虑？」\n"
	text += "• 解决：针对顾虑提供解决方案\n\n"

	text += "⚠️ 原则:\n"
	text += "• 保持冷静，不要反驳\n"
	text += "• 认同客户感受\n"
	text += "• 提供解决方案而非争论\n"

	return text
}

// formatClosingText formats closing stage text.
func (a *SalesCoachAgent) formatClosingText(c *coachContext) string {
	text := "🤝 成交建议\n\n"

	text += "🎯 成交信号:\n"
	text += "• 点头表示认同\n"
	text += "• 询问售后问题\n"
	text += "• 询问价格细节\n"
	text += "• 主动触摸产品\n\n"

	text += "💬 成交话术:\n"
	text += "• 「好的，我现在就帮您下单？」\n"
	text += "• 「您是现金还是刷卡？」\n"
	text += "• 「这款今天活动就结束了，要帮您保留吗？」\n\n"

	text += "⚠️ 注意:\n"
	text += "• 不要给客户压力\n"
	text += "• 尊重客户决定\n"

	return text
}

// formatFollowUpText formats follow-up stage text.
func (a *SalesCoachAgent) formatFollowUpText(c *coachContext) string {
	text := "📱 跟进建议\n\n"

	text += "✅ 当天跟进:\n"
	text += "• 发送产品使用教程\n"
	text += "• 告知售后服务方式\n\n"

	text += "📅 定期回访:\n"
	text += "• 购买后3天：了解使用情况\n"
	text += "• 购买后7天：解答疑问\n"
	text += "• 购买后30天：满意度调查\n\n"

	text += "💬 推荐话术:\n"
	text += "• 「张先生，您好，上次您买的产品用得还习惯吗？」\n"

	return text
}

// =============================================================================
// LLM Enhancement (Optional)
// =============================================================================

// enhanceWithLLM uses LLM to provide personalized coaching.
func (a *SalesCoachAgent) enhanceWithLLM(c *coachContext) string {
	if a.llmMgr == nil {
		return ""
	}

	// Build context summary
	var contextParts []string
	if c.Customer != nil {
		contextParts = append(contextParts,
			fmt.Sprintf("客户: %s, 等级: %s", c.Customer.Name, c.Customer.Segment))
	}
	if c.Product != nil {
		contextParts = append(contextParts,
			fmt.Sprintf("产品: %s, 价格: ¥%.2f", c.Product.Name, c.Product.Price))
	}
	if c.Context != "" {
		contextParts = append(contextParts, fmt.Sprintf("情境: %s", c.Context))
	}

	prompt := fmt.Sprintf(`
请为销售员提供%s阶段的个性化建议。

客户信息: %s

请用简洁的语言给出3-5条实用建议。
`,
		c.Stage, agentcommon.JoinStrings(contextParts, "; "))

	// Call LLM (simplified - would use actual LLM client)
	return prompt
}

// =============================================================================
// Stage Navigation
// =============================================================================

// NextStage returns the next stage in the sales process.
func NextStage(current SalesStage) SalesStage {
	switch current {
	case StageGreeting:
		return StageDiscovery
	case StageDiscovery:
		return StagePresentation
	case StagePresentation:
		return StageHandlingObjection
	case StageHandlingObjection:
		return StageClosing
	case StageClosing:
		return StageFollowUp
	default:
		return StageGreeting
	}
}

// StageProgress returns the progress percentage for a stage.
func StageProgress(stage SalesStage) int {
	progress := map[SalesStage]int{
		StageGreeting:          15,
		StageDiscovery:         30,
		StagePresentation:      50,
		StageHandlingObjection: 70,
		StageClosing:           85,
		StageFollowUp:          100,
	}
	return progress[stage]
}
