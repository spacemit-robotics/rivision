/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    goal_compiler.go
 * @Brief     :    Phase3 GoalCompiler —— NL → Recipe (关键词路由 + 输入抽取 + 追问).
 * @History   :
 *    2026-10-28 Initial: Phase 3 (契约 §4.2 / §6.4)
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rivision/rivision_hub/hub_app/internal/scope"
)

// GoalStatus 是编译结果状态 (契约 §6.4 响应 status).
type GoalStatus string

const (
	// GoalReady 可直接执行 (recipe 已定, 必填输入齐全).
	GoalReady GoalStatus = "ready"
	// GoalNeedsInput 缺必填输入 (missing 非空, 需追问).
	GoalNeedsInput GoalStatus = "needs_input"
	// GoalAmbiguous 多个候选分差小 (alternatives 供二选一).
	GoalAmbiguous GoalStatus = "ambiguous"
	// GoalNoMatch 无可用 Recipe.
	GoalNoMatch GoalStatus = "no_match"
)

// CompileRequest 是编译输入 (契约 §6.4 POST /api/v1/goals).
type CompileRequest struct {
	RawText   string         `json:"raw_text"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id"`
	CameraIDs []string       `json:"camera_ids"`
	TimeRange string         `json:"time_range"`
	Source    GoalSource     `json:"source"`
	Extra     map[string]any `json:"extra"`
}

// CompileResult 是编译结果 (契约 §6.4 响应体).
type CompileResult struct {
	GoalID string     `json:"goal_id"`
	Status GoalStatus `json:"status"`
	// Confidence 匹配置信度, **归一化到 [0, 1]**.
	//
	// ★ 2026-11-02 修正 (bug #goal-confidence-unnormalized):
	//   原实现直接把 keywordScore 的**原始累计分**塞进来 (如 7.5),
	//   而 keywordScore 是"命中权重之和", **无上界** (slug token 2.0 × N
	//   + tag 1.5 × M + name 1.5 × K + boost 1.5 × B + desc 1.0).
	//   ⇒ 前端按 "置信度 X/10" 渲染时出现 "75/10" —— 数值 > 1 即为**不可信信号**.
	//
	//   语义澄清 (这是本次修复的原理依据):
	//     keywordScore 的**用途**是"排序 + 阈值判定", 它是**相对量纲**
	//     (ReadyThreshold=1.0 / AmbiguityMargin=0.5 都是在这个量纲上定义的).
	//     而 confidence 的**用途**是"给人看 / 给上层判断有多确定", 它必须是
	//     **绝对量纲** (0-1 的概率/置信度).
	//
	//   ⇒ 两者不能共用一个数. 修复方式: 内部继续用原始分做阈值判定,
	//     对外**显式归一化** (见 normalizeConfidence).
	//
	//   ★ 为什么不用"命中数/总关键词数" (另一种常见归一化):
	//     Recipe 的关键词集合大小不固定 (slug+tags+name+boost),
	//     不同 Recipe 的分母不可比 ⇒ 跨 Recipe 比较会失真.
	//     而 saturation 曲线是**单调**的, 保持了原始分的**序关系**
	//     (a > b ⇒ norm(a) > norm(b)), 排序语义不变.
	Confidence float64 `json:"confidence"`
	Recipe     *RecipeSummary `json:"recipe,omitempty"`
	Inputs     map[string]any `json:"inputs"`
	Missing    []string       `json:"missing"`
	// Alternatives 候选 (ambiguous 时 ≥2, ready 时 0-1 个次优供参考).
	Alternatives []GoalCandidate `json:"alternatives"`
	SOPPreview   *RecipeSOP      `json:"sop_preview,omitempty"`
	TaskID       string          `json:"task_id,omitempty"`
}

// RecipeSummary 是响应中的 Recipe 摘要 (契约 §6.4 recipe 字段).
type RecipeSummary struct {
	ID      string `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Version int    `json:"version"`
	Summary string `json:"summary"`
}

// GoalCompiler 把用户自然语言编译成 Recipe + 输入实参.
//
// ★ 设计: 两层路由 (契约未规定算法, 这是本实现的选择):
//  1. 关键词层 (KeywordRouter): 零依赖、可解释、中文友好.
//     每个 Recipe 靠 (slug/name/description/tags + 管理员配的 keywords)
//     累计命中分. 无 LLM 依赖 ⇒ 离线可用、延迟 <10ms.
//  2. LLM 层 (可选, LLMScorer 接口): 当关键词层最高分 < threshold 或
//     前两名分差 < margin 时, 若配了 LLMScorer 则让 LLM 二选一;
//     否则直接返回 ambiguous 由用户选.
//     输入抽取: 按 Recipe.Inputs 定义逐项抽取 —— camera_ids/time_range 上下文
//     优先, 其次 Extra, 其次 Default; required 且无值 ⇒ missing.
type GoalCompiler struct {
	Store Store
	// KeywordBoost: recipe_id → 额外关键词 (运营可配, 不改 Recipe 本体).
	KeywordBoost map[string][]string
	// ReadyThreshold: 最高分 ≥ 此值才算 ready 候选 (默认 1.0).
	ReadyThreshold float64
	// AmbiguityMargin: 前两名分差 < 此值 ⇒ ambiguous (默认 0.5).
	AmbiguityMargin float64
	// LLMScorer: 可选的 LLM 二裁 (nil ⇒ 纯关键词).
	LLMScorer LLMScorer
}

// LLMScorer 是可选的 LLM 重排接口 (Phase3 预留, 默认 nil 不启用).
type LLMScorer interface {
	// Score 对候选打分 (返回与输入等长的分数, 0-1).
	Score(ctx context.Context, rawText string, candidates []*Recipe) ([]float64, error)
}

// NewGoalCompiler 构造默认编译器.
func NewGoalCompiler(store Store) *GoalCompiler {
	return &GoalCompiler{
		Store:           store,
		KeywordBoost:    map[string][]string{},
		ReadyThreshold:  1.0,
		AmbiguityMargin: 0.5,
	}
}

// Compile 执行 NL → Recipe 编译 (只编译不执行).
func (g *GoalCompiler) Compile(ctx context.Context, req *CompileRequest) (*CompileResult, error) {
	if req == nil || strings.TrimSpace(req.RawText) == "" {
		return nil, fmt.Errorf("orchestration: raw_text required")
	}
	// 1) 取全部 published recipe.
	published, _, err := g.Store.ListRecipes(ctx, RecipeFilter{State: string(RecipePublished), Limit: 200})
	if err != nil {
		return nil, fmt.Errorf("orchestration: list recipes: %w", err)
	}
	if len(published) == 0 {
		goal := g.saveGoal(ctx, req, "", 0, nil, nil, 0)
		return &CompileResult{GoalID: goalIDOf(goal), Status: GoalNoMatch,
			Inputs: map[string]any{}}, nil
	}

	// 2) 关键词打分.
	scored := g.scoreAll(req.RawText, published)
	sort.Slice(scored, func(i, j int) bool { return scored[i].score > scored[j].score })

	// 3) LLM 二裁 (可选, 仅在模糊时触发以省 token).
	if g.LLMScorer != nil && len(scored) >= 2 &&
		scored[0].score-scored[1].score < g.AmbiguityMargin {
		if llmScores, err := g.LLMScorer.Score(ctx, req.RawText, topRecipes(scored, 3)); err == nil {
			for i, s := range llmScores {
				if i < len(scored) && i < 3 {
					scored[i].score = scored[i].score*0.4 + s*3.0 // LLM 占主导
				}
			}
			sort.Slice(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
		}
	}

	best := scored[0]
	alts := make([]GoalCandidate, 0, 2)
	for i := 1; i < len(scored) && i < 3; i++ {
		if scored[i].score <= 0 {
			continue
		}
		alts = append(alts, GoalCandidate{
			RecipeID: scored[i].r.ID, RecipeName: scored[i].r.Name,
			Score: normalizeConfidence(scored[i].score), Reason: scored[i].reason,
		})
	}

	// 4) 无命中.
	if best.score < g.ReadyThreshold {
		goal := g.saveGoal(ctx, req, "", 0, nil, toCands(scored, 2), 0)
		return &CompileResult{GoalID: goalIDOf(goal), Status: GoalNoMatch,
			Confidence: normalizeConfidence(best.score), Inputs: map[string]any{},
			Alternatives: toCands(scored, 2)}, nil
	}

	// 5) 模糊 (前两名接近).
	if len(scored) >= 2 && scored[0].score-scored[1].score < g.AmbiguityMargin {
		goal := g.saveGoal(ctx, req, best.r.ID, best.r.Version, nil,
			append([]GoalCandidate{{
				RecipeID: best.r.ID, RecipeName: best.r.Name,
				Score: normalizeConfidence(best.score), Reason: best.reason,
			}}, alts...), best.score)
		return &CompileResult{GoalID: goalIDOf(goal), Status: GoalAmbiguous,
			Confidence: normalizeConfidence(best.score), Recipe: summarize(best.r),
			Inputs: map[string]any{}, Alternatives: append([]GoalCandidate{{
				RecipeID: best.r.ID, RecipeName: best.r.Name,
				Score: normalizeConfidence(best.score), Reason: best.reason,
			}}, alts...), SOPPreview: &best.r.SOP}, nil
	}

	// 6) 输入抽取.
	inputs, missing := g.extractInputs(req, best.r)
	goal := g.saveGoal(ctx, req, best.r.ID, best.r.Version, inputs, alts, best.score)
	res := &CompileResult{
		GoalID: goalIDOf(goal), Confidence: normalizeConfidence(best.score),
		Recipe: summarize(best.r), Inputs: inputs, Missing: missing,
		Alternatives: alts, SOPPreview: &best.r.SOP,
	}
	if len(missing) > 0 {
		res.Status = GoalNeedsInput
	} else {
		res.Status = GoalReady
	}
	return res, nil
}

// CompileAndStart 编译 + ready 时自动建 Task (契约 §6.4: status=ready 时 task 已创建).
//
// autoStart=false ⇒ 只编译 (等价 preview).
//
// ★ v2.0 (WP0/WP3): 编译期固化三样东西 ——
//  1. Scope  (声明范围): 固化成 Task.Scope 后执行期只读不改 ⇒ 范围不漂移;
//  2. Budget (资源上界): 预算不足在**建 Task 之前**就失败;
//  3. IntentKey (意图幂等): 同一句话 + 同一范围 ⇒ 同一个 Task.
func (g *GoalCompiler) CompileAndStart(ctx context.Context, req *CompileRequest, autoStart bool) (*CompileResult, error) {
	res, err := g.Compile(ctx, req)
	if err != nil {
		return nil, err
	}
	if !autoStart || res.Status != GoalReady || res.Recipe == nil {
		return res, nil
	}

	// ★ v2.0: 先构造声明范围.
	//
	//	为什么范围在**编译期**确定而不是执行期:
	//	  编译期是唯一能同时看到"用户原话 + 请求上下文 + Recipe 声明"的时刻.
	sc, err := g.buildScope(ctx, req, res.Recipe)
	if err != nil {
		return res, err
	}

	// ★ v2.0: 范围未定义且未显式声明全量 ⇒ 拒绝建 Task.
	//
	//	这是"范围诚实性"的关键闸门: 以前是"没传摄像头 = 查全部",
	//	现在必须显式. 否则"查全部"这个**最贵**的行为会静默成为默认,
	//	并产出一份范围错误却状态全绿的报告 (审计断点 F3 的事故形态).
	if sc.Empty() {
		return res, fmt.Errorf("orchestration: scope undefined " +
			"(camera_ids or time_range required; use explicit_all to request full scope)")
	}

	// ★ v2.0: 预算可行性前置校验.
	//	预算不足 ⇒ 在建 Task 之前就失败, 而不是跑到一半被截断.
	//	(跑到一半被截断会留下半成品状态与半发生的副作用.)
	budget := g.buildBudget(ctx, res.Recipe)
	if need := requiredAgentSteps(ctx, g.Store, res.Recipe.ID, res.Recipe.Version); need > budget.MaxSteps {
		return res, fmt.Errorf("orchestration: budget insufficient: recipe needs %d steps, budget %d",
			need, budget.MaxSteps)
	}

	now := time.Now().Unix()

	// ★ v2.0: 声明范围 (幂等键用) —— 与解析后的绝对窗口分开构造.
	//
	//	为什么分开: 见 IntentKey 的说明. 绝对窗口每次求值都不同,
	//	用它做幂等键 ⇒ 同一句话提交两次 ⇒ 两个任务 (幂等失效).
	intentScope := g.buildIntentScope(ctx, req, res.Recipe)

	task := &Task{
		ID:       "task-" + uuid.NewString()[:8],
		GoalID:   res.GoalID,
		RecipeID: res.Recipe.ID, RecipeVer: res.Recipe.Version,
		UserID: req.UserID, SessionID: req.SessionID,
		Status: TaskPending, Inputs: res.Inputs,
		Scope:     sc,
		Budget:    budget,
		CreatedAt: now, UpdatedAt: now,
	}
	if task.Inputs == nil {
		task.Inputs = map[string]any{}
	}

	// ★ v2.0: 意图级幂等键.
	//
	//	IntentKey = H(recipe_id ‖ version ‖ raw_text ‖ scope_hash)
	//	同一句话 + 同一范围 ⇒ 同一个 Task (第二次返回首个的 task_id).
	//
	//	为什么不用 task_id: task_id 每次都新 ⇒ 挡不住重复.
	//
	// ★★ 关键 (2026-10-30 修复): scope_hash 必须基于**声明范围**,
	//	而不是"解析后的绝对时间窗".
	//
	//	为什么这是必须的:
	//	  buildScope 会把 "1h" 这类相对串解析成绝对 epoch 区间,
	//	  而解析基准是 time.Now() ⇒ 同一句话在两秒内提交两次,
	//	  得到两个**不同**的绝对窗口 ⇒ 两个不同的 scope_hash
	//	  ⇒ 两个不同的 IntentKey ⇒ **幂等失效, 任务跑两遍**.
	//	  实测: 连续两次 POST /goals (同一句话 + 同一 camera_ids + 同一 "1h")
	//	  生成了 task-45d03c48 与 task-e0a1fc00 两个任务.
	//
	//	原理: 幂等键要表达"用户**意图**上是否同一件事".
	//	  "最近1小时" 无论何时求值都指同一意图 ⇒ 必须用相对表达式参与哈希.
	//	  而 Task.Scope 仍保留**解析后的绝对窗口**用于实际查询 ——
	//	  两者分工不同, 不应混用.
	//
	// ★★★ 2026-11-02 修复 (bug #intent-key-cross-session-collision):
	//
	//	原实现的 IntentKey **不含用户/会话维度**, 造成两个独立的缺陷:
	//
	//	  缺陷 1 (跨会话串扰):
	//	    用户 A 在会话 S1 说"巡查一下东门昨天有没有异常", 任务建好;
	//	    用户 B 在会话 S2 说**完全相同**的话 (同一摄像头 + 同一时间表达)
	//	    ⇒ 命中 A 的 Task ⇒ B 拿到的是 A 的任务, B 的会话里根本没有这个任务.
	//	    实测 (2026-11-02, 浏览器 e2e):
	//	      goal-57ed0a0c.session_id = e930b884 (新会话)
	//	      task-d3de2ab6.session_id = 28cb7345 (旧会话)  ← 串了
	//	      task-d3de2ab6.goal_id    = goal-d204de3a (旧 goal) ← 也串了
	//
	//	  缺陷 2 (终态任务被复用):
	//	    即便同一会话, 若旧 Task 已经 succeeded/failed, 再问一遍同样的问题
	//	    应当**重新执行**, 而原实现直接返回旧 Task ⇒ 用户永远拿不到新结果.
	//
	//	⇒ 修复 (两处):
	//	  (a) IntentKey 增加 user_id ‖ session_id 维度 ⇒ 跨会话不串.
	//	      ★ 为什么用 session_id 而不是只用 user_id:
	//	        同一用户在同一句话下**换了个会话** (如"新建对话"后重问),
	//	        语义上是"重新问一次" ⇒ 应当重新执行.
	//	        而同一会话内的重复提交 (前端重试 / 网络抖动) 才应被幂等吞掉.
	//	        ⇒ session_id 才是正确的粒度.
	//	  (b) 复用时检查旧 Task 状态: 终态 (succeeded/failed/cancelled/expired)
	//	      **不**复用 ⇒ 新建任务.
	//	      ★ 原理: 幂等键表达的是"同一件事**正在**做", 而不是一个历史存档.
	//	        一个已完成的巡查不需要重跑, 但用户**再问一次**是要新答案.
	task.IntentKey = IntentKey(res.Recipe.ID, res.Recipe.Version, req.RawText, intentScope,
		task.UserID, task.SessionID)

	// 先查重, 再建.
	//
	// ★ 2026-11-02: 只有**非终态**的旧 Task 才可复用.
	//   终态任务复用 ⇒ 用户重新问却拿到旧结果 (缺陷 2).
	if existing, err := g.Store.FindTaskByIntentKey(ctx, task.IntentKey); err == nil && existing != nil {
		if !existing.Status.IsTerminal() {
			res.TaskID = existing.ID
			// ★ 复用时必须把 goal_id 指回**本次**的 goal,
			//   否则前端卡片显示的 goal 与 task 对不上号.
			_ = g.linkGoalTask(ctx, res.GoalID, existing.ID)
			return res, nil
		}
		// 终态 ⇒ 落到下面建新任务.
	}
	if err := g.Store.SaveTask(ctx, task); err != nil {
		return nil, fmt.Errorf("orchestration: create task: %w", err)
	}
	res.TaskID = task.ID
	// ★ 2026-11-02: 建任务后把 goal_id 回写到 goal 表.
	//
	//	否则 GET /orch/goals/:id 的 task_id 永远是空 (实测 goal-57ed0a0c.task_id=""),
	//	前端卡片拿不到"这个目标对应哪个任务"的权威链接.
	_ = g.linkGoalTask(ctx, res.GoalID, task.ID)
	return res, nil
}

// linkGoalTask 把 task_id 回写到 goal 表 (best-effort).
//
// ★ 为什么需要:
//   Goal 与 Task 是两张表, 建 Task 时 goal 已经落库.
//   不回写 ⇒ GET /orch/goals/:id 的 task_id 为空
//   ⇒ 前端卡片里的"任务 xxx"只能靠 payload 里的临时值, 与 DB 不一致.
//
// ★ 为什么 best-effort (忽略错误):
//   这只是**审计字段**的补全, 不该让"编译成功"变成"失败".
func (g *GoalCompiler) linkGoalTask(ctx context.Context, goalID, taskID string) error {
	if goalID == "" || taskID == "" {
		return nil
	}
	goal, err := g.Store.GetGoal(ctx, goalID)
	if err != nil || goal == nil {
		return err
	}
	if goal.TaskID == taskID {
		return nil
	}
	goal.TaskID = taskID
	return g.Store.SaveGoal(ctx, goal)
}

// IntentKey 计算意图级幂等键.
//
// ★ 为什么维度是 (recipe, version, raw_text, scope) 而不是 task_id:
//
//	用户第二次说同一句话 (或前端重试) 时, 语义上就是**同一件事**.
//	用 task_id 会让每次都新建 Task ⇒ 跑两遍 + 投两次 (用户视角: "说两遍").
//
//	为什么含 scope: 同一句话但范围不同 ⇒ 是两件事, 必须各跑一次.
//
//	为什么含 version: Recipe 改版后语义已变 ⇒ 不应复用旧 Task.
//
// ★★★ 2026-11-02: 增加 owner 维度 (bug #intent-key-cross-session-collision).
//
//	原签名只有 (recipe, version, raw_text, scope), 缺少"**谁**在问"这一维.
//	后果: 不同会话 (乃至不同用户) 说**完全相同**的话时命中同一个 Task:
//	  - 用户 B 拿到用户 A 的任务 (数据串扰, 且 B 的会话里查不到这个任务);
//	  - 实测: goal-57ed0a0c(session=e930b884) 复用了
//	    task-d3de2ab6(session=28cb7345, goal=goal-d204de3a).
//
//	⇒ owner 维度 = user_id ‖ session_id:
//	  - user_id 隔离不同用户;
//	  - session_id 隔离同一用户的不同会话
//	    (新建对话后重问 ⇒ 语义上是"再问一次", 应当重新执行).
//
//	★ 为什么用 variadic 保持向后兼容:
//	  既有单测 (idempotency_test.go / runner_test.go) 以 4 参调用,
//	  且那些测试验证的正是"同用户同会话同范围 ⇒ 同键"这一性质.
//	  省略 owner 时 owner 维度为空串 ⇒ 旧调用方行为不变.
func IntentKey(recipeID string, recipeVer int, rawText string, sc scope.Scope, owner ...string) string {
	payload := recipeID + "\x00" + strconv.Itoa(recipeVer) + "\x00" +
		strings.TrimSpace(rawText) + "\x00" + string(sc.Canonical())
	// ★ owner 维度: user_id ‖ session_id (顺序固定, 中间用不可见分隔符).
	//   分隔符用 \x00 与其它字段一致 ⇒ 避免拼接歧义
	//   (如 user="ab"+session="c" vs user="a"+session="bc" 撞车).
	for _, o := range owner {
		payload += "\x00" + o
	}
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// buildIntentScope 构造**声明范围** (用于幂等键).
//
// ★ 与 buildScope 的区别 (这是幂等成立的关键):
//
//	buildScope     → 解析后的绝对窗口 (now-1h … now), 用于**实际查询**;
//	buildIntentScope → 声明表达式本身 ("1h"), 用于**意图标识**.
//
// ★ 为什么必须分开 (bug #intent-key-not-idempotent, 2026-10-30):
//
//	绝对窗口每次求值都不同 ⇒ 幂等键每次都不同 ⇒ 同��句话提交两次
//	就会跑两个任务. 实测确实如此 (task-45d03c48 / task-e0a1fc00).
//
//	声明表达式是**稳定**的: "1h" 永远是 "1h".
//	⇒ 同一句话 + 同一摄像头 + 同一时间表达 ⇒ 同一意图 ⇒ 同一任务.
//
// ★ 但"同一意图"不等于"同一范围":
//
//	两个请求若一个写 "1h" 一个写 "60m", 语义相同但字符串不同.
//	这里统一**归一化** (见 normalizeTimeExpr), 使二者等价.
func (g *GoalCompiler) buildIntentScope(ctx context.Context, req *CompileRequest, summary *RecipeSummary) scope.Scope {
	sc := scope.Scope{CameraIDs: req.CameraIDs}

	// time_range: 请求里显式给的优先, 否则用 Recipe 声明的默认值.
	//
	// ★ 2026-11-02: 与 extractInputs 一致地做**校验** ——
	//   非法值 ("}} " 等) 必须被丢弃并回落到 Recipe 默认值,
	//   否则 time_expr 会把垃圾值带进**幂等键** ⇒ 同句话意图键不稳.
	expr := validTimeRange(req.TimeRange)
	if expr == "" {
		if r, err := g.Store.GetRecipe(ctx, summary.ID, summary.Version); err == nil && r != nil {
			for _, in := range r.Inputs {
				if in.Key != "time_range" || in.Default == nil {
					continue
				}
				if s, ok := in.Default.(string); ok {
					expr = validTimeRange(s)
					break
				}
			}
		}
	}
	sc.TimeExpr = normalizeTimeExpr(expr)

	// camera_ids 的兜底: Extra 里可能已有抽取结果.
	if len(sc.CameraIDs) == 0 {
		if v, ok := req.Extra["camera_ids"]; ok {
			if ids, ok := v.([]string); ok {
				sc.CameraIDs = ids
			}
		}
	}
	return sc.Normalize()
}

// validTimeRange 校验时间范围表达式, 返回**可安全采纳**的值.
//
// ★ 校验规则 (全部满足才采纳):
//  1. 非空;
//  2. 不含模板标记 ("{{" / "}}") —— 未展开的模板片段;
//  3. 能被 scope 解析成合法窗口 (相对时长或绝对区间).
//
// ★ 为什么需要 (2026-11-02, bug #time-range-template-pollution):
//
//	线上实证: goal-fdf9e37b 的 inputs.time_range = "}} "
//	⇒ LLM 把未展开的模板片段当成时间范围.
//
//	若不校验, 这个垃圾值会:
//	  - 落进 task.Inputs (数据污染);
//	  - 变成 scope.time_expr (幂等键基于垃圾 ⇒ 同句话意图键不稳).
//
//	★ 为什么"丢弃 + 回落默认值"而不是"报错":
//	  时间范围是 **inferred (可推断) 输入**, 不是必填.
//	  用户说"巡查一下门口异常"没提时间 ⇒ 系统用 Recipe 默认窗口
//	  (如 "8h") 是**期望行为**, 而非错误.
//	  ⇒ 非法值应当被静默丢弃并回落, 不应让整个请求失败.
//
//	★ 为什么校验 3 (能否解析) 而不是只查模板标记:
//	  垃圾值的形态不止模板片段 —— LLM 也可能吐
//	  "最近", "昨天下午", "" 之类无法解析的自然语言.
//	  ⇒ 以"能否解析"为准绳, 覆盖面最广.
func validTimeRange(expr string) string {
	e := strings.TrimSpace(expr)
	if e == "" {
		return ""
	}
	// 模板标记 (未展开的模板片段) ⇒ 非法.
	if strings.Contains(e, "{{") || strings.Contains(e, "}}") {
		return ""
	}
	// 必须能解析成合法窗口.
	if _, ok := scope.ParseAnyRange(e, time.Now()); !ok {
		return ""
	}
	return e
}

// normalizeTimeExpr 归一化时间表达式, 让语义相同的写法等价.
//
// ★ "1h" 与 "60m" 语义相同 ⇒ 必须产生相同哈希, 否则用户换个说法
//
//		就会绕过幂等 (退化成"每次都新建任务").
//
//		规则:
//	  - 纯时长串 ("1h"/"90m"/"7d") ⇒ 归一到**分钟**.
//	  - 绝对区间 ("1234567890-1234567999") ⇒ 原样保留 (本身已是绝对值).
//	  - 无法识别 ⇒ 原样保留 (宁可不合并, 也不错误合并).
func normalizeTimeExpr(expr string) string {
	if expr == "" {
		return ""
	}
	// 绝对区间: 形如 "start-end" 或 "start/end".
	if strings.ContainsAny(expr, "-/") {
		return expr
	}
	// 纯时长串 ⇒ 归一到分钟.
	//
	// ★ 用 time.ParseDuration 而不是 scope.ParseWindow:
	//   ParseWindow 会把时长解析成**绝对窗口** (依赖 now),
	//   那样反而又引入了时间依赖. 这里只需要时长本身.
	d, err := time.ParseDuration(normalizeDurationUnit(expr))
	if err != nil {
		return expr
	}
	mins := int(d.Minutes())
	if mins <= 0 {
		return expr
	}
	return fmt.Sprintf("%dm", mins)
}

// normalizeDurationUnit 把 "1h"/"7d"/"90m" 规范成 time.ParseDuration 能吃的形式.
//
// ★ time.ParseDuration 不认识 "d" (天), 认 "h"/"m"/"s".
//
//	故把 "7d" 换算成 "168h" (不是 "7h" —— 否则 7 天会变成 7 小时).
func normalizeDurationUnit(expr string) string {
	expr = strings.TrimSpace(expr)
	// 提取数字部分与单位.
	i := 0
	for i < len(expr) && expr[i] >= '0' && expr[i] <= '9' {
		i++
	}
	num, unit := expr[:i], strings.ToLower(expr[i:])
	switch unit {
	case "d":
		days, err := strconv.Atoi(num)
		if err != nil {
			return expr
		}
		return strconv.Itoa(days*24) + "h"
	case "":
		return num + "m"
	default:
		return num + unit
	}
}

// buildScope 从请求与 Recipe 声明构造范围.
//
// ★ 优先级:
//  1. 请求里的 camera_ids / time_range (用户显式给的);
//  2. Recipe 输入声明的默认值 (如 time_range 默认 "1h");
//  3. 都没有 ⇒ Empty() ⇒ 调用方拒绝执行.
//
// ★ 返回的是**解析后的绝对窗口** —— 用于实际查询 (Task.Scope).
//
//	幂等键必须用 buildIntentScope (声明范围), 原因见 CompileAndStart.
func (g *GoalCompiler) buildScope(ctx context.Context, req *CompileRequest, summary *RecipeSummary) (scope.Scope, error) {
	sc := scope.Scope{CameraIDs: req.CameraIDs}

	// time_range: 优先请求里的 (相对串或绝对区间), 其次 Recipe 默认.
	//
	// ★ 2026-11-02: 非法时间范围不再尝试解析 (直接跳过 ⇒ 回落默认值).
	//   与 extractInputs / buildIntentScope 保持一致.
	if v := validTimeRange(req.TimeRange); v != "" {
		if rng, ok := scope.ParseAnyRange(v, time.Now()); ok {
			sc.Time = rng
		}
	}
	if sc.Time.IsZero() {
		r, err := g.Store.GetRecipe(ctx, summary.ID, summary.Version)
		if err == nil && r != nil {
			for _, in := range r.Inputs {
				if in.Key != "time_range" || in.Default == nil {
					continue
				}
				if s, ok := in.Default.(string); ok {
					if rng, ok := scope.ParseAnyRange(s, time.Now()); ok {
						sc.Time = rng
						break
					}
				}
			}
		}
	}

	// camera_ids 的兜底: Recipe 声明的 camera_ids 输入若已被抽取, 用它.
	if len(sc.CameraIDs) == 0 {
		if v, ok := req.Extra["camera_ids"]; ok {
			if ids, ok := v.([]string); ok {
				sc.CameraIDs = ids
			}
		}
	}
	// ★ 同时记录**声明表达式** (相对串), 便于审计与幂等键的一致性校验.
	//	解析后的绝对窗口用于查询, 声明表达式用于意图标识.
	sc.TimeExpr = g.buildIntentScope(ctx, req, summary).TimeExpr
	return sc.Normalize(), nil
}

// buildBudget 依据 Recipe 声明生成预算.
//
// ★ 预算按步数放大: 每个 agent 步至少消耗 1 次工具调用.
func (g *GoalCompiler) buildBudget(ctx context.Context, summary *RecipeSummary) Budget {
	b := DefaultBudget()
	r, err := g.Store.GetRecipe(ctx, summary.ID, summary.Version)
	if err != nil || r == nil {
		return b
	}
	agentSteps := 0
	for _, s := range r.Steps {
		if s.Kind == StepAgent {
			agentSteps++
		}
	}
	// +2 的余量: 条件分支与可能的补偿步骤.
	if agentSteps+2 > b.MaxSteps {
		b.MaxSteps = agentSteps + 2
	}
	if agentSteps*2 > b.MaxToolCalls {
		b.MaxToolCalls = agentSteps * 2
	}
	return b
}

// requiredAgentSteps 返回 Recipe 需要的 agent 步数 (供预算可行性校验).
func requiredAgentSteps(ctx context.Context, store Store, recipeID string, version int) int {
	r, err := store.GetRecipe(ctx, recipeID, version)
	if err != nil || r == nil {
		return 0
	}
	n := 0
	for _, s := range r.Steps {
		if s.Kind == StepAgent {
			n++
		}
	}
	return n
}

// Choose 用户从 alternatives 选定 Recipe (契约 POST /goals/:id/choose).
func (g *GoalCompiler) Choose(ctx context.Context, goalID, recipeID string, req *CompileRequest) (*CompileResult, error) {
	goal, err := g.Store.GetGoal(ctx, goalID)
	if err != nil || goal == nil {
		return nil, fmt.Errorf("orchestration: goal %q not found", goalID)
	}
	r, err := g.Store.GetRecipe(ctx, recipeID, 0)
	if err != nil || r == nil {
		return nil, fmt.Errorf("orchestration: recipe %q not found", recipeID)
	}
	inputs, missing := g.extractInputs(req, r)
	goal.RecipeID = r.ID
	goal.RecipeVer = r.Version
	goal.Inputs = inputs
	goal.Missing = missing
	goal.Confidence = 1.0 // 用户亲选 ⇒ 置信拉满
	_ = g.Store.SaveGoal(ctx, goal)
	res := &CompileResult{GoalID: goal.ID, Recipe: summarize(r),
		Inputs: inputs, Missing: missing, Confidence: 1.0, SOPPreview: &r.SOP}
	if len(missing) > 0 {
		res.Status = GoalNeedsInput
	} else {
		res.Status = GoalReady
	}
	return res, nil
}

// Supply 补齐 missing 输入后重新编译 (契约 POST /goals/:id/supply).
func (g *GoalCompiler) Supply(ctx context.Context, goalID string, answers map[string]any) (*CompileResult, error) {
	goal, err := g.Store.GetGoal(ctx, goalID)
	if err != nil || goal == nil {
		return nil, fmt.Errorf("orchestration: goal %q not found", goalID)
	}
	r, err := g.Store.GetRecipe(ctx, goal.RecipeID, goal.RecipeVer)
	if err != nil || r == nil {
		return nil, fmt.Errorf("orchestration: recipe %q not found", goal.RecipeID)
	}
	if goal.Inputs == nil {
		goal.Inputs = map[string]any{}
	}
	for k, v := range answers {
		goal.Inputs[k] = v
	}
	var missing []string
	for _, in := range r.Inputs {
		if !in.Required {
			continue
		}
		if _, ok := goal.Inputs[in.Key]; !ok {
			missing = append(missing, in.Key)
		}
	}
	goal.Missing = missing
	_ = g.Store.SaveGoal(ctx, goal)
	res := &CompileResult{GoalID: goal.ID, Recipe: summarize(r),
		Inputs: goal.Inputs, Missing: missing,
		Confidence: goal.Confidence, SOPPreview: &r.SOP}
	if len(missing) > 0 {
		res.Status = GoalNeedsInput
	} else {
		res.Status = GoalReady
	}
	return res, nil
}

// ── 内部 ────────────────────────────────────────────────────────────────

type scoredRecipe struct {
	r      *Recipe
	score  float64
	reason string
}

// scoreAll 对全部 recipe 关键词打分.
func (g *GoalCompiler) scoreAll(raw string, recipes []*Recipe) []scoredRecipe {
	out := make([]scoredRecipe, 0, len(recipes))
	for _, r := range recipes {
		s, reason := keywordScore(raw, r, g.KeywordBoost[r.ID])
		out = append(out, scoredRecipe{r: r, score: s, reason: reason})
	}
	return out
}

// keywordScore 关键词命中计分.
//
// 权重: slug token 2.0 / tag 1.5 / name 1.5 / keywordBoost 1.5 / description 1.0.
// 中英混排: 统一转小写后子串匹配; 中文无分词 —— 子串命中即算 (召回优先,
// 精排靠阈值 + 模糊二选一兜底).
func keywordScore(raw string, r *Recipe, boost []string) (float64, string) {
	text := strings.ToLower(raw)
	var score float64
	var hits []string
	add := func(weight float64, keyword, reason string) {
		kw := strings.ToLower(strings.TrimSpace(keyword))
		if kw == "" || len(kw) < 2 {
			return
		}
		if strings.Contains(text, kw) {
			score += weight
			hits = append(hits, reason)
		}
	}
	// slug 按 -/_ 切 token.
	for _, tok := range strings.FieldsFunc(r.Slug, func(c rune) bool { return c == '-' || c == '_' }) {
		add(2.0, tok, "slug:"+tok)
	}
	for _, t := range r.Tags {
		add(1.5, t, "tag:"+t)
	}
	// name 按标点/空格切 (中英文混排时中文整段也参与子串匹配).
	for _, tok := range strings.FieldsFunc(r.Name, func(c rune) bool {
		return c == ' ' || c == '，' || c == '、' || c == ',' || c == '(' || c == ')' || c == '（' || c == '）'
	}) {
		add(1.5, tok, "name:"+tok)
	}
	add(1.0, r.Description, "desc")
	for _, kw := range boost {
		add(1.5, kw, "kw:"+kw)
	}
	reason := "关键词命中(" + strings.Join(hits, ",") + ")"
	if len(hits) == 0 {
		reason = "无关键词命中"
	}
	return score, reason
}

// extractInputs 按 Recipe.Inputs 定义抽取实参.
func (g *GoalCompiler) extractInputs(req *CompileRequest, r *Recipe) (map[string]any, []string) {
	inputs := map[string]any{}
	var missing []string
	for _, in := range r.Inputs {
		// 1) 上下文直供: camera_ids / time_range.
		switch in.Key {
		case "camera_id", "camera_ids":
			if len(req.CameraIDs) > 0 {
				if strings.Contains(in.Type, "[]") {
					inputs[in.Key] = req.CameraIDs
				} else {
					inputs[in.Key] = req.CameraIDs[0]
				}
				continue
			}
		case "window", "time_range":
			// ★ 必须**校验**后再采纳 (2026-11-02, bug #time-range-template-pollution).
			//
			//	线上实证 (2026-11-02, goals 表):
			//	  goal-fdf9e37b: raw_text="巡查一下门口异常"
			//	    inputs = {"camera_ids":["cam-1"],"time_range":"}} "}
			//	  ⇒ LLM 把一个**未展开的模板片段** "}} " 当成了时间范围.
			//
			//	后果链:
			//	  1. scope.Time 解析失败 ⇒ 落 Recipe 默认值 (表面正常);
			//	  2. 但 task.Inputs.time_range 存的是 "}} " ⇒ **数据污染落库**;
			//	  3. time_expr 也变成 "}}" ⇒ 幂等键基于垃圾值 ⇒
			//	     同一句话的意图键不稳定 (本该是同一个任务).
			//
			//	根因: LLM 抽取结果**从不校验**就进了 inputs.
			//
			//	⇒ 修复: 时间范围必须能被 scope 解析成合法窗口才采纳,
			//	  否则**丢弃并回落到 Recipe 默认值**.
			if v := validTimeRange(req.TimeRange); v != "" {
				inputs[in.Key] = v
				continue
			}
		}
		// 2) Extra 透传.
		//
		// ★ 时间范围同样需要校验 (LLM 抽取的 Extra 也可能是垃圾).
		if req.Extra != nil {
			if v, ok := req.Extra[in.Key]; ok {
				if in.Key == "window" || in.Key == "time_range" {
					if sv, ok := v.(string); ok {
						if valid := validTimeRange(sv); valid != "" {
							inputs[in.Key] = valid
							continue
						}
						// 非法 ⇒ 跳过, 落到 Default 分支.
						break
					}
				}
				inputs[in.Key] = v
				continue
			}
		}
		// 3) Default.
		if in.Default != nil {
			inputs[in.Key] = in.Default
			continue
		}
		// 4) 缺失.
		if in.Required {
			missing = append(missing, in.Key)
		}
	}
	// Inferred 非必填但可推断的 —— 标记来源 (当前实现: 缺省不填, 留给 LLMScorer 层).
	return inputs, missing
}

// saveGoal 落库 (best-effort: 存失败不阻断编译).
func (g *GoalCompiler) saveGoal(ctx context.Context, req *CompileRequest,
	recipeID string, recipeVer int, inputs map[string]any,
	alts []GoalCandidate, conf float64) *Goal {
	src := req.Source
	if src == "" {
		src = GoalUserNL
	}
	if inputs == nil {
		inputs = map[string]any{}
	}
	goal := &Goal{
		ID:     "goal-" + uuid.NewString()[:8],
		UserID: req.UserID, SessionID: req.SessionID,
		RawText: req.RawText, RecipeID: recipeID, RecipeVer: recipeVer,
		Inputs: inputs, Confidence: normalizeConfidence(conf), Source: src,
		Alternatives: alts, CreatedAt: time.Now().Unix(),
	}
	// missing 由调用方在 Compile 里回填? —— 这里直接算一次 (幂等).
	_ = ctx
	_ = g.Store.SaveGoal(ctx, goal)
	return goal
}

func goalIDOf(g *Goal) string {
	if g == nil {
		return ""
	}
	return g.ID
}

func summarize(r *Recipe) *RecipeSummary {
	if r == nil {
		return nil
	}
	summary := r.Description
	if len(summary) > 120 {
		summary = string([]rune(summary)[:120]) + "…"
	}
	return &RecipeSummary{ID: r.ID, Slug: r.Slug, Name: r.Name, Version: r.Version, Summary: summary}
}

func toCands(scored []scoredRecipe, n int) []GoalCandidate {
	var out []GoalCandidate
	for i := 0; i < len(scored) && i < n; i++ {
		if scored[i].score <= 0 {
			continue
		}
		out = append(out, GoalCandidate{
			RecipeID: scored[i].r.ID, RecipeName: scored[i].r.Name,
			Score: normalizeConfidence(scored[i].score), Reason: scored[i].reason,
		})
	}
	return out
}

func topRecipes(scored []scoredRecipe, n int) []*Recipe {
	var out []*Recipe
	for i := 0; i < len(scored) && i < n; i++ {
		out = append(out, scored[i].r)
	}
	return out
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100
}

// normalizeConfidence 把 keywordScore 的原始累计分归一化到 [0, 1].
//
// ★ 原理 (为什么是饱和曲线而不是线性除法):
//
//	keywordScore 是**无上界的加权命中和**, 直接线性除以某个常数
//	(如 /10) 会在分数高时"撞顶" (永远 1.0, 失去区分度),
//	在分数低时又给出虚高的值.
//
//	饱和曲线 conf = 1 - exp(-score/k) 满足:
//	  1. **单调递增** ⇒ 保持原始分的严格序关系
//	     (score_a > score_b ⇒ conf_a > conf_b) —— 排序语义不变;
//	  2. **值域有界** (0, 1) ⇒ 永远是合法的置信度;
//	  3. **无人工上限** ⇒ 不需要为不同 Recipe 维护分母.
//
//	★ k 的取值依据 (SaturationPoint):
//	  ReadyThreshold = 1.0 ⇒ "刚够 ready"的配方分数约为 1.0.
//	  取 k = 1.0 ⇒ conf(1.0) = 1-e^-1 ≈ 0.632.
//	  即"刚达标的匹配"落在 63% 置信度, 强匹配 (score≥3) 落在 95%,
//	  极强匹配 (score≥5) 落在 99.3% —— 与人的直觉一致:
//	  关键词层是**召回优先**的启发式, 满分本就不该轻易给.
const ConfidenceSaturationPoint = 1.0

// normalizeConfidence 归一化置信度.
func normalizeConfidence(score float64) float64 {
	if score <= 0 {
		return 0
	}
	c := 1 - math.Exp(-score/ConfidenceSaturationPoint)
	if c > 1 {
		return 1
	}
	if c < 0 {
		return 0
	}
	return round2(c)
}
