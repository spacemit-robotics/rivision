/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    store.go
 * @Brief     :    编排层持久化接口 —— Recipe/Task/Checkpoint/Approval/补偿台账.
 * @History   :
 *    2026-10-28 Initial: Phase 2
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Store 是编排层的持久化接口.
//
// ★ 为什么要定义接口而不是直接用 *sql.DB:
//
//	引擎核心 (dag.go / engine.go) 需要被**单元测试**覆盖, 而测试不应
//	依赖真实 SQLite. 定义窄接口后, 单测可用内存实现, 集成用 SQL 实现.
//
// ★ 语义约束 (实现方必须遵守):
//
//  1. AppendCheckpoint 的 seq 必须**单调递增且唯一** (per task).
//     实现方应使用 (task_id, seq) 唯一索引 + 自增 id 保证.
//  2. Checkpoint **不物理删除** (append-only) —— 恢复是"追加更大 seq",
//     不是"重写历史".
//  3. 审批决策 (DecideApproval) 必须**幂等**: 重复 approve 同一审批
//     返回同一个结果, 不报错、不重复通知.
//  4. 补偿台账的 RecordCompensation 必须幂等 (按 task_id+seq).
type Store interface {
	// SaveRecipe 保存 Recipe (upsert).
	SaveRecipe(ctx context.Context, r *Recipe) error
	// GetRecipe 按 id 取 Recipe (指定版本; version<=0 ⇒ 最新 published).
	GetRecipe(ctx context.Context, id string, version int) (*Recipe, error)
	// GetRecipeBySlug 按 slug 取最新 published.
	GetRecipeBySlug(ctx context.Context, slug string) (*Recipe, error)
	// ListRecipes 按条件列举.
	ListRecipes(ctx context.Context, filter RecipeFilter) ([]*Recipe, int, error)
	// PublishRecipe 发布新版本 (version+1) 并写快照.
	PublishRecipe(ctx context.Context, r *Recipe, publishedBy, note string) error
	// ArchiveRecipe 归档.
	ArchiveRecipe(ctx context.Context, id string) error

	// SaveTask 保存 Task (upsert).
	SaveTask(ctx context.Context, t *Task) error
	// GetTask 按 id 取 Task.
	GetTask(ctx context.Context, id string) (*Task, error)
	// ListTasks 按条件列举.
	ListTasks(ctx context.Context, filter TaskFilter) ([]*Task, int, error)
	// UpdateTaskStatus 更新任务状态与时间戳.
	UpdateTaskStatus(ctx context.Context, id string, status TaskStatus, errMsg, pausedReason string) error

	// FindTaskByIntentKey 按意图幂等键查 Task (不存在 ⇒ nil, nil).
	//
	// ★ 语义: 同一句话 + 同一范围编译两次 ⇒ 必须命中**同一个** Task,
	//   否则会跑两遍并投递两次 (用户视角: "同一件事说两遍").
	FindTaskByIntentKey(ctx context.Context, intentKey string) (*Task, error)

	// ClaimNextPendingTask 原子领取一个 pending Task (抢占式).
	//
	// ★ 语义: 返回的 Task 已被置为 running, 调用方负责执行与终态落库.
	//	没有可领的 Task 时返回 (nil, nil).
	//
	// ★ 为什么需要原子性: 多个 Hub 实例并发时, 同一个 Task 只能被一个领走,
	//   否则会重复执行 + 重复投递.
	ClaimNextPendingTask(ctx context.Context, now int64) (*Task, error)

	// AppendCheckpoint 追加一条 checkpoint (append-only).
	//
	// 返回写入的 checkpoint (含分配的 seq).
	AppendCheckpoint(ctx context.Context, cp *TaskCheckpoint) (*TaskCheckpoint, error)
	// ListCheckpoints 列出某任务的 checkpoint (按 seq 升序).
	ListCheckpoints(ctx context.Context, taskID string, fromSeq int, limit int) ([]*TaskCheckpoint, error)
	// NextCheckpointSeq 返回该任务下一个可用 seq.
	NextCheckpointSeq(ctx context.Context, taskID string) (int, error)
	// SaveRunState 持久化可重入状态 (供 resume).
	SaveRunState(ctx context.Context, taskID string, state *RunState) error
	// LoadRunState 读取可重入状态 (不存在 ⇒ nil, nil).
	LoadRunState(ctx context.Context, taskID string) (*RunState, error)

	// SaveStepRun 保存一步执行明细.
	SaveStepRun(ctx context.Context, r *TaskStepRun) error
	// ListStepRuns 列出某任务的执行明细.
	ListStepRuns(ctx context.Context, taskID string) ([]*TaskStepRun, error)

	// CreateApproval 创建待审批单.
	CreateApproval(ctx context.Context, a *TaskApproval) error
	// GetApproval 按 id 取审批.
	GetApproval(ctx context.Context, id string) (*TaskApproval, error)
	// ListApprovals 列出待审批 (status 可空 ⇒ 全部).
	ListApprovals(ctx context.Context, taskID, status string, limit int) ([]*TaskApproval, error)
	// DecideApproval 决策 (幂等).
	DecideApproval(ctx context.Context, id, decision, decidedBy, comment string) (*TaskApproval, error)

	// SaveGoal 保存 Goal (upsert).
	SaveGoal(ctx context.Context, g *Goal) error
	// GetGoal 按 id 取 Goal.
	GetGoal(ctx context.Context, id string) (*Goal, error)
	// ListGoals 按用户/会话列举 (limit<=0 ⇒ 50).
	ListGoals(ctx context.Context, userID, sessionID string, limit int) ([]*Goal, error)

	// RecordCompensation 登记补偿台账 (幂等).
	RecordCompensation(ctx context.Context, c *Compensation) error
	// ListCompensations 列出某任务的补偿记录 (按 seq 升序).
	ListCompensations(ctx context.Context, taskID string) ([]*Compensation, error)
	// UpdateCompensationStatus 更新补偿状态.
	UpdateCompensationStatus(ctx context.Context, id, status, errMsg string, at int64) error
}

// RecipeFilter 是 Recipe 列表过滤条件.
type RecipeFilter struct {
	State    string
	Industry string
	Tag      string
	Keyword  string
	Limit    int
	Offset   int
}

// TaskFilter 是 Task 列表过滤条件.
type TaskFilter struct {
	UserID        string
	Status        string
	RecipeID      string
	CorrelationID string
	Start         int64
	End           int64
	Limit         int
	Offset        int
}

// ApprovalToken 生成审批 token (SHA-256).
//
// 格式与现有 waterfall token 机制同构: 对 (task_id, step_id, salt) 取摘要.
// 用途: 审批接口的防误操作凭证 —— 即使有审批 id, 也要 token 匹配才能决策.
//
// ★ 为什么用 SHA-256 而不是随机 token:
//
//	随机 token 需要存储与查表; 摘要 token 可**离线校验** (给定三个输入
//	即可复算), 且不可伪造 (不知道 salt 就算不出). 生产 salt 用 task 创建
//	时间戳 (已持久化), 不增加存储.
func ApprovalToken(taskID, stepID string, salt int64) string {
	sum := sha256.Sum256([]byte(taskID + "|" + stepID + "|" + strconv.FormatInt(salt, 10)))
	return hex.EncodeToString(sum[:])
}

// VerifyApprovalToken 校验审批 token.
func VerifyApprovalToken(taskID, stepID string, salt int64, token string) bool {
	return token != "" && ApprovalToken(taskID, stepID, salt) == token
}

// ── 内存实现 (单测用) ────────────────────────────────────────────────────

// MemStore 是内存 Store 实现 (单测与本地开发).
//
// ⚠️ **不是并发安全的生产实现** —— 仅用于测试.
type MemStore struct {
	// ★ 2026-10-30: 并发保护.
	//
	//	MemStore 之前**完全没有锁**, 而 Engine 支持**并行步骤**
	//	(engine.go Run → 多个 goroutine 跑 execStep → persistCheckpoint
	//	→ AppendCheckpoint), 于是并发写 m.checkpoints / m.nextCkptSeq
	//	⇒ 真 data race, 且 map 并发写是 **fatal error** (进程直接挂).
	//
	//	RWMutex 而不是 Mutex: 读多写少 (ListXxx / GetXxx 是热路径).
	mu          sync.RWMutex
	goals       map[string]*Goal
	recipes     map[string]*Recipe
	recipeOrder []string
	// ★ v2.0 (G-17 收尾): 历史版本的步骤快照.
	//
	//   key   = recipe_id
	//   内层 = version → 该版本的步骤.
	//
	//   ★ 为什么需要: MemStore 的 recipes 是 id→单条 (与 SQL 侧同构,
	//     publish 原地覆盖). 若不留历史, 则"取历史版本"永远取不到,
	//     与 SQLStore 的行为**不一致** ⇒ 单测绿、生产红.
	//   ⇒ 每次保存/发布配方时都把当前 steps 归档到对应版本.
	recipeSteps map[string]map[int][]RecipeStep
	tasks       map[string]*Task
	checkpoints map[string][]*TaskCheckpoint
	runStates   map[string]*RunState
	stepRuns    map[string][]*TaskStepRun
	approvals   map[string]*TaskApproval
	comps       map[string][]*Compensation
	nextCkptSeq map[string]int
	nextCompSeq map[string]int
}

// NewMemStore 创建内存 Store.
func NewMemStore() *MemStore {
	return &MemStore{
		goals:       map[string]*Goal{},
		recipes:     map[string]*Recipe{},
		recipeSteps: map[string]map[int][]RecipeStep{},
		tasks:       map[string]*Task{},
		checkpoints: map[string][]*TaskCheckpoint{},
		runStates:   map[string]*RunState{},
		stepRuns:    map[string][]*TaskStepRun{},
		approvals:   map[string]*TaskApproval{},
		comps:       map[string][]*Compensation{},
		nextCkptSeq: map[string]int{},
		nextCompSeq: map[string]int{},
	}
}

// SaveRecipe 实现 Store.
func (m *MemStore) SaveRecipe(_ context.Context, r *Recipe) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r == nil {
		return fmt.Errorf("orchestration: nil recipe")
	}
	if _, ok := m.recipes[r.ID]; !ok {
		m.recipeOrder = append(m.recipeOrder, r.ID)
	}
	cp := *r
	cp.Steps = cloneRecipeSteps(r.Steps)
	m.recipes[r.ID] = &cp
	// ★ v2.0 (G-17 收尾): 归档该版本的步骤 (供历史版本读取).
	m.archiveRecipeStepsLocked(r.ID, r.Version, r.Steps)
	return nil
}

// archiveRecipeStepsLocked 把某版本的步骤归档到历史表 (调用方必须持写锁).
//
// ★ 为什么: recipes 只存一行 (publish 原地覆盖), 历史版本的 steps
//   是"取历史版本"的唯一数据来源 (与 SQL 侧 recipe_steps 同构).
func (m *MemStore) archiveRecipeStepsLocked(recipeID string, version int, steps []RecipeStep) {
	if m.recipeSteps == nil {
		m.recipeSteps = map[string]map[int][]RecipeStep{}
	}
	byVer, ok := m.recipeSteps[recipeID]
	if !ok {
		byVer = map[int][]RecipeStep{}
		m.recipeSteps[recipeID] = byVer
	}
	// 拷贝一份, 避免调用方后续修改切片影响历史.
	cp := make([]RecipeStep, len(steps))
	copy(cp, steps)
	byVer[version] = cp
}

// GetRecipe 实现 Store.
//
// ★★★ G-17 收尾 (2026-10-30, bug #task-failed-recipe-not-found-actually-version-skew):
//
//	与 SQLStore.GetRecipe 保持**同一套版本钉死语义** (否则单测通过、
//	生产失败 —— 这正是本次线上事故的形态).
//
//	SQL 侧的真实数据形态:
//	  · recipes 表按 id 主键只存**一行**; publish 是原地 UPDATE version=version+1
//	    ⇒ 旧版本的那一行被覆盖, 只剩最新版本.
//	  · 但 recipe_steps 按 (recipe_id, version) **完整保留**所有历史版本的步骤.
//
//	⇒ 于是"取某一历史版本"的正确做法是:
//	  元信息取当前行 (publish 只改 version/state/时间戳, 其余字段各版本一致),
//	  步骤取该 version 的历史行.
//
//	旧实现只在 r.Version == version 时返回 ⇒ 历史版本一律 nil
//	⇒ Runner 把"版本钉死"的任务误判成"recipe 不存在" ⇒ 任务被标 failed.
func (m *MemStore) GetRecipe(_ context.Context, id string, version int) (*Recipe, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.recipes[id]
	if !ok {
		return nil, nil
	}
	if version > 0 && r.Version != version {
		// ★ 版本不匹配 ⇒ 用当前元信息 + 历史 steps 合成 (若有).
		//
		//   MemStore 的历史 steps 存在 m.recipeSteps[recipeID][version].
		hist, hok := m.recipeSteps[id][version]
		if !hok || len(hist) == 0 {
			return nil, nil
		}
		cp := *r
		cp.Version = version
		cp.Steps = cloneRecipeSteps(hist)
		cp.State = RecipePublished
		return &cp, nil
	}
	cp := *r
	// ★ P0 FIX (2026-10-30, bug #publish-mutates-stored-recipe):
	//
	//	必须**深拷贝** Steps, 否则调用方拿到副本后改 steps 会**改到库里的那份**:
	//	  r2, _ := GetRecipe(id, 0)      // 浅拷贝, r2.Steps 与库里共享底层数组
	//	  r2.Steps[0].Name = "v2-step"   // ⇒ 库里的 v1 也变成 "v2-step"
	//	  PublishRecipe(r2)              // ⇒ 归档 "旧版本" 时存进去的已是 v2 的步骤
	//	  ⇒ 历史版本 v1 的 steps 被 v2 污染 ⇒ 版本钉死取回错误的配方.
	//
	//	这正是本次版本钉死回归测试抓到的失败 (期望 v1-step, 实得 v2-step).
	cp.Steps = cloneRecipeSteps(r.Steps)
	return &cp, nil
}

// cloneRecipeSteps 深拷贝步骤切片 (拷贝元素, 而非仅拷贝切片头).
//
// ★ 必须拷贝**元素**, 不能只拷贝切片头 —— RecipeStep 内部含 map 字段
//   (Args / DependsOn), 只拷切片头仍会共享 map ⇒ 同样的别名问题.
func cloneRecipeSteps(steps []RecipeStep) []RecipeStep {
	if steps == nil {
		return nil
	}
	out := make([]RecipeStep, len(steps))
	for i, st := range steps {
		out[i] = st
		if st.Args != nil {
			out[i].Args = make(map[string]string, len(st.Args))
			for k, v := range st.Args {
				out[i].Args[k] = v
			}
		}
		if st.DependsOn != nil {
			out[i].DependsOn = make([]string, len(st.DependsOn))
			copy(out[i].DependsOn, st.DependsOn)
		}
	}
	return out
}

// GetRecipeBySlug 实现 Store.
func (m *MemStore) GetRecipeBySlug(_ context.Context, slug string) (*Recipe, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, id := range m.recipeOrder {
		r := m.recipes[id]
		if r.Slug == slug && r.State == RecipePublished {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}

// ListRecipes 实现 Store.
func (m *MemStore) ListRecipes(_ context.Context, f RecipeFilter) ([]*Recipe, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*Recipe
	for _, id := range m.recipeOrder {
		r := m.recipes[id]
		if f.State != "" && string(r.State) != f.State {
			continue
		}
		if f.Industry != "" && r.Industry != f.Industry {
			continue
		}
		if f.Keyword != "" &&
			!strings.Contains(r.Name, f.Keyword) &&
			!strings.Contains(r.Description, f.Keyword) {
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	total := len(out)
	return paginate(out, f.Limit, f.Offset), total, nil
}

// PublishRecipe 实现 Store.
func (m *MemStore) PublishRecipe(_ context.Context, r *Recipe, _, _ string) error {
	if r == nil {
		return fmt.Errorf("orchestration: nil recipe")
	}
	// ★ 注意: 这里**不能**调用 m.SaveRecipe ——
	//   PublishRecipe 自己已持 m.mu.Lock(), 而 SaveRecipe 也会 Lock ⇒
	//   Go 的 sync.RWMutex 不可重入 ⇒ 自我死锁.
	//   因此直接做与 SaveRecipe 等价的写入.
	m.mu.Lock()
	defer m.mu.Unlock()
	// ★ v2.0 (G-17 收尾): **先**归档**旧版本**的步骤, 再升版本.
	//
	//   publish 语义是 "旧版本原地覆盖成新版本" (与 SQL 侧一致),
	//   所以在覆盖之前必须把旧版本的 steps 存进历史表,
	//   否则旧版本就永远读不到了 (线上事故 task-e8daf47d 的成因).
	old, exists := m.recipes[r.ID]
	if exists {
		m.archiveRecipeStepsLocked(r.ID, old.Version, old.Steps)
	}
	r.Version++
	r.State = RecipePublished
	r.PublishedAt = time.Now().Unix()
	if _, ok := m.recipes[r.ID]; !ok {
		m.recipeOrder = append(m.recipeOrder, r.ID)
	}
	cp := *r
	cp.Steps = cloneRecipeSteps(r.Steps)
	m.recipes[r.ID] = &cp
	// 新版本的 steps 也要归档 (它就是当前版本).
	m.archiveRecipeStepsLocked(r.ID, r.Version, r.Steps)
	return nil
}

// ArchiveRecipe 实现 Store.
func (m *MemStore) ArchiveRecipe(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.recipes[id]; ok {
		r.State = RecipeArchived
	}
	return nil
}

// SaveTask 实现 Store.
func (m *MemStore) SaveTask(_ context.Context, t *Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t == nil {
		return fmt.Errorf("orchestration: nil task")
	}
	cp := *t
	m.tasks[t.ID] = &cp
	return nil
}

// GetTask 实现 Store.
func (m *MemStore) GetTask(_ context.Context, id string) (*Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	if !ok {
		return nil, nil
	}
	cp := *t
	return &cp, nil
}

// FindTaskByIntentKey 实现 Store.
func (m *MemStore) FindTaskByIntentKey(_ context.Context, intentKey string) (*Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if intentKey == "" {
		return nil, nil
	}
	for _, t := range m.tasks {
		if t.IntentKey == intentKey {
			cp := *t
			return &cp, nil
		}
	}
	return nil, nil
}

// ClaimNextPendingTask 实现 Store.
//
// ★ 内存实现无并发保证 (MemStore 本身就不是并发安全的), 这里只保证语义正确:
//
//	取 created_at 最早的 pending → 置 running.
func (m *MemStore) ClaimNextPendingTask(_ context.Context, now int64) (*Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *Task
	for _, t := range m.tasks {
		if t.Status != TaskPending {
			continue
		}
		if best == nil || t.CreatedAt < best.CreatedAt {
			best = t
		}
	}
	if best == nil {
		return nil, nil
	}
	best.Status = TaskRunning
	best.StartedAt = now
	best.UpdatedAt = now
	cp := *best
	return &cp, nil
}

// ListTasks 实现 Store.
func (m *MemStore) ListTasks(_ context.Context, f TaskFilter) ([]*Task, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*Task
	for _, t := range m.tasks {
		if f.UserID != "" && t.UserID != f.UserID {
			continue
		}
		if f.Status != "" && string(t.Status) != f.Status {
			continue
		}
		if f.RecipeID != "" && t.RecipeID != f.RecipeID {
			continue
		}
		if f.CorrelationID != "" && t.CorrelationID != f.CorrelationID {
			continue
		}
		if f.Start > 0 && t.CreatedAt < f.Start {
			continue
		}
		if f.End > 0 && t.CreatedAt > f.End {
			continue
		}
		cp := *t
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	total := len(out)
	return paginate(out, f.Limit, f.Offset), total, nil
}

// UpdateTaskStatus 实现 Store.
func (m *MemStore) UpdateTaskStatus(_ context.Context, id string, status TaskStatus, errMsg, paused string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tasks[id]; ok {
		t.Status = status
		t.Error = errMsg
		t.PausedReason = paused
		t.UpdatedAt = time.Now().Unix()
	}
	return nil
}

// AppendCheckpoint 实现 Store.
func (m *MemStore) AppendCheckpoint(_ context.Context, cp *TaskCheckpoint) (*TaskCheckpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cp == nil {
		return nil, fmt.Errorf("orchestration: nil checkpoint")
	}
	seq := cp.Seq
	if seq <= 0 {
		seq = m.nextCkptSeq[cp.TaskID] + 1
	}
	cp.Seq = seq
	m.nextCkptSeq[cp.TaskID] = seq
	cp.ID = int64(len(m.checkpoints[cp.TaskID]) + 1)
	if cp.CreatedAt == 0 {
		cp.CreatedAt = time.Now().Unix()
	}
	cp.StateBytes = len(cp.State)
	m.checkpoints[cp.TaskID] = append(m.checkpoints[cp.TaskID], cp)
	return cp, nil
}

// ListCheckpoints 实现 Store.
//
// ★ fromSeq 的语义是"已推送" (exclusive 下界) —— 与 SQLStore 对齐:
//
//	只返回 seq > fromSeq 的行. fromSeq=0 ⇒ 不过滤 (从头开始).
//	(2026-10-28 線上 SSE 重复推送 bug 的同源修复: 之前是 seq >= fromSeq,
//	导致 fromSeq 那一行每次都被重复推送.)
func (m *MemStore) ListCheckpoints(_ context.Context, taskID string, fromSeq, limit int) ([]*TaskCheckpoint, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*TaskCheckpoint
	for _, cp := range m.checkpoints[taskID] {
		if fromSeq > 0 && cp.Seq <= fromSeq {
			continue
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// NextCheckpointSeq 实现 Store.
func (m *MemStore) NextCheckpointSeq(_ context.Context, taskID string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.nextCkptSeq[taskID] + 1, nil
}

// SaveRunState 实现 Store.
func (m *MemStore) SaveRunState(_ context.Context, taskID string, state *RunState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if state == nil {
		return nil
	}
	cp := *state
	m.runStates[taskID] = &cp
	return nil
}

// LoadRunState 实现 Store.
func (m *MemStore) LoadRunState(_ context.Context, taskID string) (*RunState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.runStates[taskID]
	if !ok {
		return nil, nil
	}
	cp := *s
	return &cp, nil
}

// SaveStepRun 实现 Store.
func (m *MemStore) SaveStepRun(_ context.Context, r *TaskStepRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r == nil {
		return fmt.Errorf("orchestration: nil step run")
	}
	cp := *r
	m.stepRuns[r.TaskID] = append(m.stepRuns[r.TaskID], &cp)
	return nil
}

// ListStepRuns 实现 Store.
func (m *MemStore) ListStepRuns(_ context.Context, taskID string) ([]*TaskStepRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stepRuns[taskID], nil
}

// CreateApproval 实现 Store.
func (m *MemStore) CreateApproval(_ context.Context, a *TaskApproval) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a == nil {
		return fmt.Errorf("orchestration: nil approval")
	}
	cp := *a
	m.approvals[a.ID] = &cp
	return nil
}

// GetApproval 实现 Store.
func (m *MemStore) GetApproval(_ context.Context, id string) (*TaskApproval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.approvals[id]
	if !ok {
		return nil, nil
	}
	cp := *a
	return &cp, nil
}

// ListApprovals 实现 Store.
func (m *MemStore) ListApprovals(_ context.Context, taskID, status string, limit int) ([]*TaskApproval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*TaskApproval
	for _, a := range m.approvals {
		if taskID != "" && a.TaskID != taskID {
			continue
		}
		if status != "" && a.Status != status {
			continue
		}
		cp := *a
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DecideApproval 实现 Store (幂等).
func (m *MemStore) DecideApproval(_ context.Context, id, decision, decidedBy, comment string) (*TaskApproval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.approvals[id]
	if !ok {
		return nil, fmt.Errorf("orchestration: approval %s not found", id)
	}
	// 幂等: 已决策则直接返回当前状态.
	if a.Status != ApprovalPending {
		cp := *a
		return &cp, nil
	}
	switch decision {
	case "approve", "approved":
		a.Status = ApprovalApproved
	case "reject", "rejected":
		a.Status = ApprovalRejected
	default:
		return nil, fmt.Errorf("orchestration: unknown decision %q", decision)
	}
	a.DecidedBy = decidedBy
	a.DecidedAt = time.Now().Unix()
	a.Comment = comment
	cp := *a
	return &cp, nil
}

// RecordCompensation 实现 Store.
func (m *MemStore) RecordCompensation(_ context.Context, c *Compensation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c == nil {
		return fmt.Errorf("orchestration: nil compensation")
	}
	// 幂等: 同一 (task_id, seq) 只登记一次.
	for _, e := range m.comps[c.TaskID] {
		if e.Seq == c.Seq {
			return nil
		}
	}
	cp := *c
	m.comps[c.TaskID] = append(m.comps[c.TaskID], &cp)
	if c.Seq > m.nextCompSeq[c.TaskID] {
		m.nextCompSeq[c.TaskID] = c.Seq
	}
	return nil
}

// ListCompensations 实现 Store.
func (m *MemStore) ListCompensations(_ context.Context, taskID string) ([]*Compensation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.comps[taskID]
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// SaveGoal 实现 Store.
func (m *MemStore) SaveGoal(_ context.Context, g *Goal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g == nil {
		return fmt.Errorf("orchestration: nil goal")
	}
	cp := *g
	m.goals[g.ID] = &cp
	return nil
}

// GetGoal 实现 Store.
func (m *MemStore) GetGoal(_ context.Context, id string) (*Goal, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.goals[id]
	if !ok {
		return nil, nil
	}
	cp := *g
	return &cp, nil
}

// ListGoals 实现 Store.
func (m *MemStore) ListGoals(_ context.Context, userID, sessionID string, limit int) ([]*Goal, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	var out []*Goal
	for _, g := range m.goals {
		if userID != "" && g.UserID != userID {
			continue
		}
		if sessionID != "" && g.SessionID != sessionID {
			continue
		}
		cp := *g
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UpdateCompensationStatus 实现 Store.
func (m *MemStore) UpdateCompensationStatus(_ context.Context, id, status, errMsg string, at int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, list := range m.comps {
		for _, c := range list {
			if c.ID == id {
				c.Status = status
				c.Error = errMsg
				c.CompensatedAt = at
				return nil
			}
		}
	}
	return nil
}

// paginate 通用分页.
func paginate[T any](items []T, limit, offset int) []T {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []T{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}
