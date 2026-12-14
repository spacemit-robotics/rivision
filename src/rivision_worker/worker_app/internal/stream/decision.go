package stream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
)

// =============================================================================
// 恢复决策器 (Recovery Decision Engine)
//
// ★ 中期重构 (2026-11-03, bug #recovery-logic-duplicated-across-7-entrypoints).
//
// 为什么要有这个文件:
//
//   恢复逻辑此前散落在 7 个入口 (reconcileLoop / reconcileFailedStreams /
//   verifyOrphanTask / healOutputPortMismatch / tryRecoverOrphanedStream /
//   startCreatedTask / persistStreamStatus), 每个入口各自实现
//   "判断 → 动作 → 更新状态" 三步.
//
//   后果是**同一语义被写了多遍**, 于是产生了 5 个同类缺陷:
//
//     1. "task 存在但没启动" 在 ReconcileWithVisionTaskd 与
//        healOutputPortMismatch 各写一遍 ⇒ 重复 StartTask (两条日志相隔 1ms).
//     2. 每个入口各自决定状态 ⇒ StatusSince 有 3 处漏初始化.
//     3. 入口之间无互斥 ⇒ StartTask 与 DeleteTask 竞态 (相隔 3ms).
//     4. 端口探测失败时 vtPort=0 直接入库 ⇒ output_port 被清零.
//     5. 29 处 "降级为 Reconciling" 的重复代码块.
//
//   本文件把"判断"抽成**纯函数**, 把"动作"收敛成有限枚举.
//   所有入口只做三件事: 采集事实 → 调 decide() → 执行动作.
//
//   设计约束:
//     - decide() 是**纯函数**: 无副作用、无 IO、不访问 Manager 状态.
//       ⇒ 可直接单元测试, 且所有入口的行为必然一致 (这是修复上述 5 个缺陷的根本).
//     - 决策与执行分离: decide() 只回答"应该做什么", 不回答"怎么做".
//       ⇒ 副作用 (StartTask/DeleteTask/DB 写入) 全部留在入口侧, 便于加锁与重试.
//     - 不引入新状态: 复用现有 7 个 StreamStatus, 不做状态语义合并 (风险过高).
// =============================================================================

// RecoveryAction 恢复动作枚举.
//
// 决策器只输出这 5 种动作之一, 不输出任何"组合动作".
// 这是刻意的: 组合动作会让"多动作之间的先后顺序"重新变成隐式约定,
// 而那正是本次重构要消除的东西.
type RecoveryAction int

const (
	// ActionNone 无需动作. 一切正常, 或当前处于过渡态应继续等待.
	ActionNone RecoveryAction = iota

	// ActionStartTask vision-taskd 中 task 已存在但**从未被启动**
	// (state = Created 或 Stopped, 且输出端口未监听).
	//
	// 动作: 调 task.start. 这是幂等的"确保它在跑"语义,
	// 而不是重新 task.create (会撞 AlreadyExists 且重新分配端口, 破坏 go2rtc 注册关系).
	ActionStartTask

	// ActionDeleteTask task 已处于终态 (Failed/Stopped/Stopping/Deleting),
	// 不会自行恢复, 需要主动释放 vision-taskd 侧的资源.
	//
	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//
	//   本动作**只允许**由"用户显式删除摄像头"触发 (Hub DELETE /cameras).
	//   内部自愈路径 (reconcile / 事件驱动 / 启动回滚) 一律不得使用它.
	//
	//   原因 (实测证明):
	//     task.delete 会执行 remove_all(<storage_root>/<task_id>/),
	//     把该任务**历史上所有的告警截图证据**一并删除.
	//     而内部自愈路径删除 task 是"系统内部动作", 用户并不知情,
	//     证据凭空消失 ⇒ 截图历史断裂 (前端"所有截图都没有了").
	//
	//   终态 task 的正确处置是 ActionRestartTask (见下), 不是删除.
	ActionDeleteTask

	// ActionRestartTask task 处于终态 (Failed/Stopped/Stopping) 或从未启动,
	// 需要**复用同一个 task** 重新拉起, 而不是删除重建.
	//
	// ★ 2026-11-06 新增 (bug #snapshot-evidence-lost-on-restart):
	//
	//   动作: task.stop → task.start (复用同一 task_id 与同一 storage 目录).
	//
	//   为什么这能保住证据 (全部为 vision-taskd 现场实测结论):
	//     ① task.start 可以复活 Failed 任务:
	//        实测 op state=Running (kind=Start), 无需 delete+create.
	//     ② task.stop + task.start 保留 storage_root/<task_id>/ 目录:
	//        实测目录 inode 不变, 快照计数递增 (新快照续写).
	//     ③ task.delete 会 remove_all 整个目录 ⇒ 证据全灭.
	//
	//   为什么这是**根治**而非缓解:
	//     证据的生命周期与 task 的生命周期解耦 ——
	//     只要 task 还在 (即便处于失败态), storage_root/<task_id>/ 就在,
	//     保留期策略 (VISION_TASKD_STORAGE_RETENTION_DAYS) 仍会裁剪目录内的旧文件,
	//     磁盘占用有界, 而历史证据连续.
	//
	//   唯一残留限制: **配置变更** (改阈值/换模型/换 RTSP URL) 时
	//   vision-taskd 的 task config 不可变 (协议无 task.update),
	//   必须 delete+create ⇒ 证据清零.
	//   这被接受为"用户显式重置该流"的合理语义 (见用户决策).
	ActionRestartTask

	// ActionRebuild task 状态正常但**输出端口没在监听** ⇒ 流实际不可用
	// (前端表现为 "mse: stream not found" 黑屏).
	//
	// 动作: 降级为 Reconciling, 交由 healOutputPortMismatch 走重建流程.
	ActionRebuild

	// ActionWait 处于过渡态 (Starting) 且尚未超过启动宽限期.
	//
	// 动作: 什么都不做, 等下一轮 reconcile.
	//   宽限期依据: vision-taskd 实测 wait_ready ≈ 9.4s,
	//   systemd TimeoutStartSec=180s ⇒ 取 120s 留足余量.
	ActionWait
)

// String 返回动作名, 用于日志.
func (a RecoveryAction) String() string {
	switch a {
	case ActionNone:
		return "none"
	case ActionStartTask:
		return "start_task"
	case ActionDeleteTask:
		return "delete_task"
	case ActionRestartTask:
		return "restart_task"
	case ActionRebuild:
		return "rebuild"
	case ActionWait:
		return "wait"
	default:
		return fmt.Sprintf("unknown(%d)", int(a))
	}
}

// RecoveryFacts 决策所需的**全部**事实.
//
// 刻意做成一个扁平的结构体: 决策器的输入必须是"可一次性采集完"的数据,
// 不能让 decide() 自己去访问 Manager 内部状态 —— 否则它就不是纯函数,
// 也就无法保证各入口行为一致.
type RecoveryFacts struct {
	// === 本地 stream 侧 ===

	// HasLocalStream 本地是否有该流的记录.
	// false ⇒ 决策器不参与 (入口应直接返回).
	HasLocalStream bool

	// LocalStatus 本地记录的状态.
	LocalStatus StreamStatus

	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//
	//	UserStopped 表示"**用户主动停的**"这个意图标记.
	//
	//	为什么必须有这个独立字段 (不能靠 LocalStatus 推断):
	//
	//	  manager.go 的状态同步会把 vt 的**瞬态**写进 LocalStatus:
	//	    vt=Stopped  ⇒ LocalStatus=Stopped
	//	    vt=Stopping ⇒ LocalStatus=Stopped
	//	    vt=Deleting ⇒ LocalStatus=Stopped
	//
	//	  ⇒ "用户主动停的流" 与 "vision-taskd 重启造成的瞬态 Stopped"
	//	    在 decide() 眼里完全无法区分.
	//	  ⇒ 两者都判删除 ⇒ vt 重启一次就把该摄像头的全部历史截图删光
	//	    (生产实测, 2026-11-06 17:52~18:18).
	//
	//	语义契约:
	//	  - **只有** StopStream (用户显式停止) 置 true;
	//	  - 状态同步路径**不得**修改它 (vt 的状态不是用户意图);
	//	  - StartStream / HandleReceive (恢复意图) 置 false.
	//
	//	★ 与 LocalStatus==Stopped 的区别:
	//	  LocalStatus 是"当前客观状态" (可被任何路径改写);
	//	  UserStopped 是"用户意图的历史" (只由用户动作写).
	//	  决策必须看后者.
	UserStopped bool

	// LocalTaskID 本地记录的 task_id (通常 == stream id).
	// 空串表示"从未在 vision-taskd 创建过 task".
	LocalTaskID string

	// LocalOutputPort 本地记录的输出端口. 0 表示未分配.
	LocalOutputPort int

	// StatusAge 本地记录**进入当前状态**的时长 (即 time.Since(StatusSince)).
	//
	// 注意: 必须是"进入当前状态至今", 不是"创建至今".
	//   用创建时间会���致老流一进入 starting 就判超时 ⇒ 状态在
	//   reconciling ↔ starting 之间无限翻转 (实测 livelock).
	StatusAge time.Duration

	// === vision-taskd 侧 ===

	// TaskExists vision-taskd 的快照里是否存在该 task.
	TaskExists bool

	// TaskState vision-taskd 侧 task 的状态 (TaskExists 为 true 时有效).
	TaskState visiontask.TaskState

	// TaskInstanceID vision-taskd 侧 task 实例 ID (vision-taskd 重启后可能重建).
	TaskInstanceID string

	// DesiredRevision vision-taskd 侧 task 的期望 revision.
	DesiredRevision int

	// === 客观事实 ===

	// PortAlive 输出端口是否真的在监听.
	//
	// 这是**最可靠的客观事实**: task.State=Running 不代表 RTSP server 已就绪
	// (vision-taskd 有 wait_ready 阶段), 但端口在监听就意味着流客观可用.
	PortAlive bool

	// FactsUnknown 表示"关键事实未知" (例如 GetTask 调用失败, 拿不到 task 状态).
	//
	// ★ 语义: 证据不足 ⇒ 决策器**不得**下达任何破坏性动作.
	//
	//   误判的代价是不对称的:
	//     - 漏判 (本该 Rebuild 却没 Rebuild) ⇒ 这一轮不动作, 下轮重试 ⇒ 可接受;
	//     - 误判 (本不该 Rebuild 却 Rebuild)   ⇒ 删除正在正常运行的 task ⇒ 视频中断.
	//
	//   所以"事实未知"必须映射到 ActionWait, 而不是让后续规则按残缺事实推断.
	FactsUnknown bool
}

// decide 是恢复决策器的唯一入口. **纯函数**, 无副作用.
//
// 决策优先级 (从高到低):
//
//  0. 事实未知 (GetTask 调用失败) → Wait  (证据不足, 不下破坏性动作)
//  1. task 不在 vision-taskd 里 → 视本地状态决定 Wait 或 Rebuild
//  2. task 是终态              → DeleteTask
//  3. 端口在监听                → None   (流客观可用, 任何状态都不动)
//  4. task 从未被启动 (Created/Stopped) → StartTask
//  5. 本地 starting 且未超时     → Wait
//  6. 其余 (端口死)             → Rebuild
//
// ★ 为什么"事实未知"排在最前面 (2026-11-03 回归修复):
//
//	GetTask 失败时我们**不知道** task 的状态. 此时若继续按残缺事实推断:
//	  - "端口没监听" ⇒ 判 Rebuild ⇒ 删除可能完好的 task (视频中断);
//	  - "端口在监听" ⇒ 判 None   ⇒ 把 Failed 的 task 谎称成 Running.
//	两种都是错的. "不知道"必须是一等公民 ⇒ 映射到 Wait (等下一轮).
//
// ★ 为什么"端口在监听"排在"task 从未启动"之前 (2026-11-03 规则顺序修正):
//
//	"端口在监听"是**客观事实** (内核告诉我们 socket 在 accept),
//	而 task.State 只是 vision-taskd 的**自述状态**.
//
//	若先判 task.State, 会出现两类错误:
//	  - task.State=Stopped 但端口还在监听 (vt 正在优雅停机, RTSP 尚未拆)
//	    ⇒ 判 StartTask ⇒ 对一个正在停机的 task 再发 StartTask.
//	  - task.State=Created 但端口已经在监听 (vt 已经启动完成, 快照滞后)
//	    ⇒ 判 StartTask ⇒ 重复启动 (撞 revision 冲突).
//
//	"端口在监听"优先 ⇒ 这两种情况都判 None ⇒ 不做任何动作 ⇒ 零副作用.
//
// 为什么"task 存在但没启动"优先于"本地 starting 超时":
//
//	Created/Stopped 是"确定没启动"的**无歧义**状态, 不需要等宽限期.
//	端口没监听也可能是"正在启动中" (正常过渡态).
//	若先判宽限期, 会把"确实没启动"误判成"还在启动" ⇒ 永远等下去 ⇒ 永不自愈.
//
// 为什么终态优先于其他:
//
//	终态 task 不会自行恢复, 任何"等待"都是空等, 必须主动清理.
func decide(f RecoveryFacts) RecoveryAction {
	// 本地无记录 ⇒ 无事可做.
	if !f.HasLocalStream {
		return ActionNone
	}

	// ---- 0. 事实未知 ⇒ 证据不足 ⇒ 等下一轮 ----
	//
	// ★ 2026-11-03 回归修复:
	//
	//   GetTask 调用失败 (超时 / ws 断开 / lease 失效) 时, 我们拿不到 task 状态.
	//   此时**任何**基于残缺事实的推断都不可靠:
	//     - 若继续往下走, "端口没监听" 会被规则 7 判成 Rebuild
	//       ⇒ 触发孤儿自愈 ⇒ 删除一个可能完好的 task (视频中断).
	//     - 若继续往下走, "端口在监听" 会被判成 None
	//       ⇒ 本地状态被推进为 Running, 而实际 vt 侧可能已经 Failed.
	//
	//   两种都是错的. 唯一安全的答案是"证据不足 ⇒ 等下一轮".
	//
	//   这条规则必须在**所有**其它规则之前 —— 它是"不知道"的一等公民.
	if f.FactsUnknown {
		return ActionWait
	}

	// ---- 1. vision-taskd 中没有这个 task ----
	if !f.TaskExists {
		// 从未创建过 task (残留记录) ⇒ 本地清理, 不是恢复动作.
		if f.LocalTaskID == "" {
			return ActionNone
		}
		// 本地是 starting 且尚未超时 ⇒ 还在启动窗口内, 等一等.
		//
		// ★ 关键: 这里**不能**无条件降级为 Rebuild.
		//   实测 (2026-11-03): vision-taskd 重启后, task.list 是**缓存视图**,
		//   短时间内可能查不到实际存在的 task. 此时立即重建 ⇒ 删掉正在
		//   启动的 task ⇒ 任务反复重建.
		//
		//   真正的丢失要等超过启动宽限期才确认 (超时 = 确实没起来).
		if f.LocalStatus == StreamStatusStarting && f.StatusAge < startingGracePeriod {
			return ActionWait
		}
		// 超过宽限期仍未出现 ⇒ 确认丢失, 交由重建流程处理.
		return ActionRebuild
	}

	// ---- 2. task 处于终态 ----
	//
	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **本次修复的核心**.
	//
	// 【原实现】
	//	switch f.TaskState {
	//	case Failed, Stopping, Deleting:
	//		return ActionDeleteTask
	//	}
	//
	// 【为什么原实现是错的 (生产实测链条, 2026-11-06 17:52~18:18)】
	//
	//	vision-taskd 重启 ⇒ task 从 Running 退化为 Stopped ⇒ worker 的状态同步
	//	(manager.go:3936) 把本地状态写成 Stopped ⇒ decide() 判 ActionDeleteTask
	//	⇒ deleteTerminalTask ⇒ DeleteTask ⇒ **remove_all(storage_root/<task_id>/)**
	//	⇒ 该摄像头的**全部历史告警截图证据**消失.
	//
	//	生产日志铁证:
	//	  17:52:51  reconcile: terminal-state owned stream detected; will DeleteTask
	//	            vt=Failed local=error
	//	  17:53:51  reconcile: terminal-state owned stream detected; will DeleteTask
	//	            vt=Failed local=error
	//	  17:54:51  reconcile: terminal-state owned stream detected; will DeleteTask
	//	            vt=Failed local=error
	//	  (每个 tick 都补发一次, 目录被反复删除)
	//
	//	★ 关键: 这里的 "Failed" **不是**用户意图, 而是 vision-taskd 重启造成的
	//	  瞬态. 把它当终态直接删除 ⇒ 系统内部动作摧毁了用户的证据.
	//
	// 【正确处置】
	//
	//	终态 task 的正确动作是 **ActionRestartTask** (task.stop → task.start 复用),
	//	而不是 ActionDeleteTask:
	//
	//	  ① task.start 能复活 Failed 任务 (实测: op state=Running, kind=Start);
	//	  ② task.stop + task.start 保留 storage_root/<task_id>/ 目录
	//	     (实测: 目录 inode 不变, 快照计数递增, 新快照续写);
	//	  ③ task.delete 会 remove_all 整个目录 ⇒ 证据全灭.
	//
	//	⇒ 证据的生命周期与 task 的生命周期**解耦**:
	//	   只要 task 还在 (哪怕失败态), storage_root/<task_id>/ 就在,
	//	   保留期策略 (VISION_TASKD_STORAGE_RETENTION_DAYS) 仍裁剪目录内的旧文件
	//	   ⇒ 磁盘占用有界, 而历史证据连续.
	//
	// 【唯一例外: Deleting】
	//
	//	Deleting 意味着删除**已经在进行中** (remove_all 已执行或即将执行).
	//	此时既不能删 (必然被拒: "delete is not allowed in state Deleting"),
	//	也不能复活 (目录即将消失). 唯一正确动作是**等待**.
	//	⇒ 映射为 ActionWait (等下一轮 reconcile 确认最终状态).
	//
	// 【Stopping 的处理】
	//
	//	Stopping 是"正在停机"的过渡态. 发 start 会有竞态 (vt 还在停).
	//	⇒ 同样映射为 ActionWait, 等它落到 Stopped 后再由规则 5 复活.
	switch f.TaskState {
	case visiontask.TaskStateFailed:
		// Failed ⇒ 复用同一个 task 复活, 保住截图证据.
		return ActionRestartTask

	case visiontask.TaskStateStopping, visiontask.TaskStateDeleting:
		// 过渡态/删除中 ⇒ 等下一轮, 不做任何破坏性动作.
		return ActionWait
	}

	// ---- 4. 端口在监听 ⇒ 流客观可用 ----
	//
	// ★ 这是最高优先级的**客观事实**: 端口在监听就意味着 RTSP server 活着,
	//   流客观可用. 此时无论 vt 的 task.State 是什么、也不管本地是不是 starting,
	//   都**不应该**判重建 —— 否则会误杀一条刚就绪的流.
	//
	// ★★ 规则顺序修正 (2026-11-03, 回归修复):
	//
	//   原实现把 "task.State=Running 且端口死 ⇒ Rebuild" 放在
	//   "本地 starting 且未超时 ⇒ Wait" **之前**, 造成两个错误:
	//
	//   (a) starting + 端口死 + vt=Running + 未超时
	//       ⇒ 旧逻辑返回 Rebuild (误判卡死) ⇒ 反复重建正在启动的流.
	//       正确应是 Wait: 端口从 StartTask 到就绪需要数秒, 期间"没监听"是正常的.
	//
	//   (b) starting + 端口**活** + vt=Running + 未超时
	//       ⇒ 旧逻辑落到 "starting 未超时 ⇒ Wait" ⇒ **不推进为 running**.
	//       而调用方 (ReconcileWithVisionTaskd) 的 ActionNone 分支
	//       恰恰是"端口在监听 ⇒ 推进为 running"!
	//       ⇒ 流永远卡在 starting, 尽管它已经就绪.
	//
	//   根因: 把"vt 状态"和"本地状态"两条正交轴串成了优先级链,
	//         而"端口是否监听"这一条客观事实被排在了最后.
	//
	//   修正后的优先级 (客观事实优先于状态推断):
	//     1. task 不存在       → 看本地状态 (Wait / Rebuild)
	//     2. task 是终态       → DeleteTask
	//     3. task 从未启动     → StartTask (Created / Stopped 且端口死)
	//     4. 端口在监听        → None (流客观可用, 无需任何动作)
	//     5. 端口没监听 + 本地 starting 且未超时 → Wait
	//     6. 端口没监听 + 其他情况              → Rebuild
	if f.PortAlive && f.LocalOutputPort > 0 {
		return ActionNone
	}

	// ---- 5. task 从未被启动 (Created / Stopped) 且端口没监听 ----
	//
	// vision-taskd 重启后, auto-start-restored-tasks 只恢复 desired_state=Running
	// 的任务. 若持久化时 desired_state 已是 Stopped, 恢复出来就是 Created
	// —— 即"存在但从未启动". 此时 RTSP server 不会被拉起 ⇒ 端口不监听 ⇒ 播放失败.
	//
	// Created/Stopped 是无歧义信号, 不需要等宽限期.
	//
	// ★ 关于 Stopped 的语义冲突 (2026-11-03, 本次重构澄清):
	//
	//   Stopped 在两条路径上有**相反**的含义, 原实现各行其是:
	//     (a) ReconcileWithVisionTaskd 的终态清扫: 本地状态是 Error/Stopped
	//         + vt 是 Stopped ⇒ DeleteTask (清理).
	//     (b) healOutputPortMismatch: vt 是 Stopped ⇒ StartTask (拉起).
	//   两条路径可能同时作用于同一个 task ⇒ 一个要删一个要启 ⇒ 行为不确定.
	//
	//   澄清后的统一规则 —— **看本地状态代表的意图**:
	//     本地 Stopped = 用户主动停的 ⇒ 尊重用户意图 ⇒ DeleteTask.
	//     本地非 Stopped (reconciling/orphaned/error/starting/running)
	//                        = 流本应存在 ⇒ 拉起它 ⇒ StartTask.
	//
	//   这样 (a)(b) 两条路径的结论就一致了, 且不会把用户主动停掉的流复活.
	//
	// ★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **本次修复的第二核心**.
	//
	// 【新发现的根本矛盾: 状态同步会摧毁"用户意图"信号】
	//
	//	manager.go:3936 的状态同步把 vt 的瞬态直接写进本地状态:
	//	  case visiontask.TaskStateStopped:  stream.Status = StreamStatusStopped
	//	  case visiontask.TaskStateStopping: stream.Status = StreamStatusStopped
	//	  case visiontask.TaskStateDeleting: stream.Status = StreamStatusStopped
	//
	//	⇒ 用户主动停的流 (LocalStatus=Stopped) 与
	//	  vision-taskd 重启造成的瞬态 Stopped, 在 decide() 眼里**无法区分**.
	//	⇒ 两者都判 ActionDeleteTask ⇒ 重启一次就删掉全部历史截图.
	//
	//	生产日志铁证 (2026-11-06):
	//	  16:53:49  stopped -> starting  vt=Starting   ← 用户停过
	//	  18:18:16   error -> starting  vt=Created    ← vt 重启后
	//	  16:55:19  terminal-state ... will DeleteTask  vt=Stopped local=stopped
	//
	// 【解法: 引入显式的 "UserStopped" 意图标记】
	//
	//	不能靠 LocalStatus 推断意图 —— 必须有一个**只由用户动作写、只由
	//	vt 状态同步不碰**的独立字段.
	//
	//	⇒ RecoveryFacts 新增 UserStopped bool:
	//	  - 只有 StopStream (用户主动停) 置 true;
	//	  - 状态同步 (manager.go:3930) **不改**它;
	//	  - StartStream / HandleReceive (恢复) 置 false.
	//
	// 【本分支的新规则】
	//
	//	  UserStopped = true  ⇒ 用户明确要停 ⇒ 尊重意图 ⇒ ActionDeleteTask
	//	                      (这是唯一允许删除的内部路径 —— 用户主动删摄像头时,
	//	                       证据清零是**可接受**的语义, 已获用户确认.)
	//	  UserStopped = false ⇒ 停机是系统内部原因 (vt 重启/崩溃/重建)
	//	                      ⇒ 证据要保住 ⇒ ActionRestartTask (stop→start 复用)
	//
	//	★ 注意 Stopped 与 Failed 的区别:
	//	  Failed   ⇒ 一定是故障 (用户不会"失败地停一条流") ⇒ 永远复活.
	//	  Stopped  ⇒ 可能是用户意图, 也可能是系统原因 ⇒ 必须看 UserStopped.
	switch f.TaskState {
	case visiontask.TaskStateStopped:
		if f.UserStopped {
			// 用户主动停的 ⇒ 尊重意图 ⇒ 清理 (含证据, 这是用户显式动作).
			return ActionDeleteTask
		}
		// 非用户意图 ⇒ 复用同一个 task 复活, 保住截图证据.
		return ActionRestartTask

	case visiontask.TaskStateCreated:
		return ActionStartTask
	}

	// ---- 6. 端口没监听 + 本地 starting 且未超宽限期 ⇒ 等一等 ----
	//
	// 还在启动窗口内 ⇒ 等下一轮 reconcile.
	// 端口从 StartTask 到 RTSP server 就绪需要数秒, 期间"没监听"是**正常**的.
	if f.LocalStatus == StreamStatusStarting && f.StatusAge < startingGracePeriod {
		return ActionWait
	}

	// ---- 7. 端口没监听 ⇒ 流客观不可用 ⇒ 重建 ----
	//
	// "假 running": task.State=Running 但 RTSP server 端口没起来.
	// 流客观不可用 ⇒ 降级为 Reconciling 走重建.
	//
	// ★ 这条分支是必需的, 不能靠前面的分支覆盖:
	//   前面的分支只处理了 "task 不在快照里" / "task 是终态" /
	//   "task 是 Created/Stopped" / "端口在监听".
	//   而 "端口死 + 非 starting 状态" 这一组合原本会落到最后的
	//   ActionNone ⇒ **假 running 的流永远不会被重建** ⇒ 永不自愈.
	return ActionRebuild
}

// =============================================================================
// 事实采集 (Fact Collection)
//
// decide() 是纯函数, 因此调用方必须先把"事实"采集齐备再交给它.
//
// 这里提供两个采集器, 把各入口原本散落的探测代码收敛成一处:
//   - collectFactsFromSnapshot: 基于 task.list 快照 (无额外 RPC, 成本最低)
//   - collectFactsFromGetTask:  基于 task.get 二次确认 (用于 list 不可信时)
// =============================================================================

// collectFactsFromSnapshot 基于 vision-taskd 的 task.list 快照采集事实.
//
// 调用方负责保证快照确实包含该 stream 的 task (否则 TaskExists 应为 false).
func (m *Manager) collectFactsFromSnapshot(s *Stream, snap *visiontask.TaskSnapshot, portAlive bool) RecoveryFacts {
	f := RecoveryFacts{
		HasLocalStream: s != nil,
		LocalStatus:    StreamStatusStarting,
	}
	if s == nil {
		return f
	}
	f.LocalStatus = s.Status
	f.LocalTaskID = s.TaskID
	f.LocalOutputPort = s.OutputPort
	f.StatusAge = statusAge(s)
	f.PortAlive = portAlive
	// ★ 2026-11-06: 透传用户意图标记 (只有用户主动停才是 true).
	f.UserStopped = s.UserStopped
	if snap != nil {
		f.TaskExists = true
		f.TaskState = snap.State
		f.TaskInstanceID = snap.TaskInstanceID
		f.DesiredRevision = snap.DesiredRevision
	}
	return f
}

// collectFactsFromGetTask 基于 task.get 的实时结果采集事实.
//
// 用于 task.list 不可信的场景 (vision-taskd 重启期间的缓存视图过期).
//
// ★ 关键: GetTask 的错误必须区分 "task 确实不存在" 与 "调用失败".
//
//	原实现把两者混为一谈 (任何 err 都当成 "task 丢失" ⇒ 触发孤儿自愈 ⇒
//	可能删掉一个正在正常运行的 task).
//
//	只有 ErrNotFound 才代表 task 真的不存在;
//	其余错误 (超时/连接断开/lease 失效) 只是"查不到", 不能作为删除依据.
func (m *Manager) collectFactsFromGetTask(s *Stream, snap *visiontask.TaskSnapshot, getErr error, portAlive bool) RecoveryFacts {
	f := m.collectFactsFromSnapshot(s, snap, portAlive)
	if snap == nil && getErr != nil {
		// 只有明确的 NotFound 才算"task 不存在".
		if !isTaskNotFoundError(getErr) {
			// 调用失败 ⇒ 事实未知 ⇒ 保守起见当作"存在" (不触发删除/重建).
			// 这样最坏情况是"这一轮不做动作", 下轮重试; 而误判的后果是删掉正常任务.
			f.TaskExists = true
			f.TaskState = visiontask.TaskStateRunning
			//
			// ★★ 2026-11-03 回归修复:
			//
			//   不能只把 TaskState 设成 Running 就完事 —— decide() 的规则 4
			//   是"端口没监听 ⇒ Rebuild". 于是"GetTask 瞬时超时 + 端口此刻没监听"
			//   (正在启动中、或端口刚被重建) 会被判成 Rebuild
			//   ⇒ 触发 tryRecoverOrphanedStream 重建并删除一个可能完好的 task.
			//
			//   这正是本函数存在的意义 (区分"查不到" vs "不存在") 被推翻的 bug.
			//
			//   正确做法: 事实未知时**不下任何破坏性动作** ⇒ 让 decide() 返回 Wait.
			//   Wait 的语义就是"证据不足, 等下一轮" —— 恰好符合"调用失败"的语义.
			//
			//   做法: 置一个"未知"标记, 由 decide() 在该标记下直接返回 Wait.
			f.FactsUnknown = true
		}
	}
	return f
}

// statusAge 计算 stream 进入当前状态的时长.
//
// ★ 必须基于 StatusSince (进入当前状态的时刻), 不能用 CreatedAt.
//
//	用 CreatedAt ⇒ 一条几小时前创建的流再次进入 starting 时, age 立刻超宽限期
//	⇒ 每轮 reconcile 都判超时 ⇒ 状态在 reconciling ↔ starting 之间无限翻转
//	(实测确认的 livelock).
func statusAge(s *Stream) time.Duration {
	if s == nil || s.StatusSince.IsZero() {
		// StatusSince 未初始化 ⇒ 无法判定年龄.
		// 返回 0 ⇒ 视为"刚刚进入当前状态" ⇒ 决策器倾向 Wait (不误杀).
		return 0
	}
	return time.Since(s.StatusSince)
}

// isTaskNotFoundError 判断错误是否代表"task 确实不存在".
//
// 只有 vision-taskd 明确返回 NotFound 才算.
// 其余 (超时/连接错误/lease 失效/临时不可用) 都只是"查不到".
func isTaskNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var callErr *visiontask.CallError
	if errors.As(err, &callErr) {
		return callErr.Code == visiontask.ErrNotFound
	}
	// 兼容非 CallError 的错误包装 (如 fmt.Errorf 包裹).
	return strings.Contains(err.Error(), "NotFound")
}

// isTaskAlreadyExistsError 判断错误是否是 vision-taskd 的 AlreadyExists.
//
// ★ 2026-11-03 新增 (bug #create-alreadyexists-livelock).
//
// AlreadyExists 语义: "task_id is already used by a different task instance or config".
// 在重建场景下, 它意味着"有旧实例占着这个 task_id" ⇒ 必须先清掉再重建,
// 否则会陷入 无限重试 (markNeedsRecovery → 再撞 AlreadyExists → ...).
func isTaskAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	var callErr *visiontask.CallError
	if errors.As(err, &callErr) {
		return callErr.Code == visiontask.ErrAlreadyExists
	}
	return strings.Contains(err.Error(), "AlreadyExists")
}

// vtStateString 把 vision-taskd 的 task 状态转成日志用的字符串.
//
// 快照可能为 nil (GetTask 失败), 此时返回 "-" 而不是 panic.
func vtStateString(snap *visiontask.TaskSnapshot) string {
	if snap == nil {
		return "-"
	}
	return string(snap.State)
}

// =============================================================================
// 状态迁移助手 (Status Transition Helpers)
//
// ★ 中期重构 (2026-11-03): 收敛 20+ 处重复的状态赋值块.
//
// 原状: "把流标记为 Reconciling 并安排 30s 后重试" 这段逻辑被复制了 20 次,
// 且**每次都不一样**:
//
//	(s.ReconcileCount++ vs s.ReconcileCount = 1)   ← 计数语义不一致
//	(s.StatusSince = time.Now()) 有 / 没有          ← 只有 2/20 处设置了
//	(s.UpdatedAt = time.Now()) 有 / 没有
//
// 其中 "StatusSince 没设置" 是最危险的一个 —— StatusSince 是
// "starting 宽限期" 判定的唯一正确基准 (见 statusAge 的注释).
// 漏设置会让 statusAge 返回一个陈旧值 ⇒ 误判超时 ⇒ 状态在
// reconciling ↔ starting 之间无限翻转 (实测 livelock).
//
// 收敛后: 语义唯一, 且强制设置 StatusSince.
// =============================================================================

// recoveryRetryDelay 是"标记需要恢复"后到下次重试的间隔.
//
// 取 30s 的依据:
//   - reconcileLoop 的 tick 是 60s ⇒ 30s 意味着最早能在下一轮前再试一次;
//   - vision-taskd 的 start→wait_ready 实测 ~9.4s ⇒ 30s 足够走完一轮启动;
//   - 过短会与 vision-taskd 的 NPU 限流打架, 过长则用户感知延迟大.
const recoveryRetryDelay = 30 * time.Second

// markNeedsRecovery 把 stream 标记为"需要恢复", 并安排下一次重试.
//
// 语义 (唯一, 不再有变体):
//   - Status        = Reconciling
//   - StatusSince   = now      (进入当前状态的时刻; 漏设会导致 livelock)
//   - ReconcileCount++         (累计失败次数; 用于日志与人工排障)
//   - NextReconcileAt = now + recoveryRetryDelay
//   - UpdatedAt     = now
//
// ★ 调用方必须已持有 m.mu (写锁), 或确保该 stream 不会被并发修改.
//
// streamID 不存在时静默返回 (调用方的 stream 可能已被并发删除).
func (m *Manager) markNeedsRecovery(streamID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.streams[streamID]
	if !ok || s == nil {
		return
	}
	now := time.Now()
	s.Status = StreamStatusReconciling
	s.StatusSince = now
	s.ReconcileCount++
	s.NextReconcileAt = now.Add(recoveryRetryDelay)
	s.UpdatedAt = now
}

// markNeedsRecoveryLocked 是 markNeedsRecovery 的"已持锁"版本.
//
// 用于调用方本来就持有 m.mu 的场景 (避免锁重入死锁).
func (m *Manager) markNeedsRecoveryLocked(s *Stream) {
	if s == nil {
		return
	}
	now := time.Now()
	s.Status = StreamStatusReconciling
	s.StatusSince = now
	s.ReconcileCount++
	s.NextReconcileAt = now.Add(recoveryRetryDelay)
	s.UpdatedAt = now
}

// markOrphaned 把 stream 标记为"孤儿" (task 在 vision-taskd 中确实丢失).
//
// 与 markNeedsRecovery 的区别:
//   - Orphaned 表示"已确认 task 不存在", 需要**重建**而非重启;
//   - 下次重试间隔更长 (5 分钟), 因为孤儿自愈走的是完整重建流程 (更重).
//
// 注意: 只有 GetTask 明确返回 NotFound 时才应调用本函数.
// 临时错误 (超时/断连) 调用它会导致误删正常运行的 task.
func (m *Manager) markOrphaned(streamID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.streams[streamID]
	if !ok || s == nil {
		return
	}
	now := time.Now()
	s.Status = StreamStatusOrphaned
	s.StatusSince = now
	s.OrphanConfirmedAt = now
	s.ReconcileCount++
	s.NextReconcileAt = now.Add(orphanRetryDelay)
	s.UpdatedAt = now
}

// markOrphanedLocked 是 markOrphaned 的"已持锁"版本.
//
// 用于调用方本来就持有 m.mu 的场景 (避免锁重入死锁).
func (m *Manager) markOrphanedLocked(s *Stream) {
	if s == nil {
		return
	}
	now := time.Now()
	s.Status = StreamStatusOrphaned
	s.StatusSince = now
	s.OrphanConfirmedAt = now
	s.ReconcileCount++
	s.NextReconcileAt = now.Add(orphanRetryDelay)
	s.UpdatedAt = now
}

// orphanRetryDelay 是孤儿自愈的重试间隔.
//
// 加速到 5 分钟 (而非默认 10 分钟), 因为孤儿意味着流当前**完全不可用*,
// 用户在等着看视频, 需要尽快重建.
const orphanRetryDelay = 5 * time.Minute

// =============================================================================
// ConfigDigest: 配置漂移检测
//
// ★ 近期修复 (2026-11-03, bug #config-digest-never-computed).
//
// 上游契约 (Reconnect_Recovery_Guide_CN.md §2.1) 要求用 config_digest 做配置漂移检测:
//
//	| daemon 有、外部有，但 digest 不同 | 标记 `ConfigDrift`; 读取双方配置后走受控重建流程 |
//
// 但 worker 侧从未计算过 digest:
//   - streams.config_digest 列一直是空串
//   - streams.generation 一直是 0
//   ⇒ **整条配置漂移检测链路是失效的**.
//
// ★ 架构决策: digest 只由 **Hub** 计算, worker 只比对.
//
//   为什么不在 worker 侧也实现一遍算法:
//     Hub 的 digest 算的是 storage.AIConfigItem 数组 (含 core_affinity / core_count),
//     而 Hub 下发给 worker 的线格式 worker.AIConfig **丢掉了这两个字段**
//     (见 hub_app/pkg/worker/registry.go 的 AIConfig 定义).
//     ⇒ worker 侧**在数学上不可能**复现出 Hub 的 digest.
//     若两侧各写一份算法, 轻则 digest 永远不等 (漂移检测静默失效),
//     重则算法漂移 (一方改了字段顺序) 而无人察觉.
//
//   因此: Hub 是业务配置的**权威来源**, 由它算出 digest 随 dispatch 一起下发;
//   worker 持久化并与上次比对 ⇒ 检测到差异就走受控重建.
//   这也符合上游文档 "外部平台保存业务期望, vision-taskd 返回设备当前事实" 的分工.
//
//   兼容性: 若 Hub 未下发 digest (旧版本 Hub), worker 退化为**本地自算**,
//   仅用于"同一 stream 自身前后对比", 不与 Hub 的 digest 混用.
// =============================================================================

// digestAIConfigItem 与 Hub 侧 storage.AIConfigItem 的字段与 json tag **逐字节一致**.
//
// ★ 关键: json tag 必须与 Hub 侧完全相同, **包括 omitempty 的有无**.
//
//	Hub 侧 (storage/camera.go):
//	  type          string  `json:"type"`
//	  model_id      string  `json:"model_id"`         ← 无 omitempty
//	  threshold     float64 `json:"threshold"`
//	  enabled       bool    `json:"enabled"`
//	  core_affinity string  `json:"core_affinity"`   ← 无 omitempty
//	  core_count    int     `json:"core_count"`       ← 无 omitempty
//
//	若 worker 侧多加了 omitempty, 空值字段会被省略 ⇒ JSON 串不同 ⇒ SHA256 不同
//	⇒ 两侧 digest **永远**不相等 ⇒ 配置漂移检测完全失效 (且极难排查).
type digestAIConfigItem struct {
	Type         string  `json:"type"`
	ModelID      string  `json:"model_id"`
	Threshold    float64 `json:"threshold"`
	Enabled      bool    `json:"enabled"`
	CoreAffinity string  `json:"core_affinity"`
	CoreCount    int     `json:"core_count"`
}

// computeConfigDigest 计算本地配置摘要.
//
// 仅用于 worker 侧的**自比较** (检测"相对上次 dispatch, 配置是否变了"),
// 不与 Hub 下发的 digest 混用 —— 原因见上方"架构决策".
//
// 算法 (与 Hub 的 computeCameraConfigDigestFromItems 保持一致):
//
//	SHA256( rtspURL | protocol | sampleFPS | JSON(aiConfigs) )
//
// 其中 JSON(aiConfigs) 是 AIConfigItem 数组的紧凑序列化, **顺序敏感**
// (不排序) —— 因为 Hub 侧也是顺序敏感的, 两侧必须同源.
//
// ★ 关键限制: worker 的线格式 AIConfig **没有** core_affinity / core_count 字段
//
//	(见 manager.go 的 AIConfig 定义), 而 Hub 的 storage.AIConfigItem 有.
//	⇒ 本函数算出的摘要与 Hub 的摘要**必然不同** (除非那两项恰好都是零值).
//	⇒ 这正是必须加 "local:" 来源标记、且禁止跨源比较的原因.
func computeConfigDigest(rtspURL, protocol string, aiConfigs []AIConfig, sampleFPS int) string {
	items := make([]digestAIConfigItem, 0, len(aiConfigs))
	for _, ac := range aiConfigs {
		items = append(items, digestAIConfigItem{
			Type:      ac.Type,
			ModelID:   ac.ModelID,
			Threshold: ac.Threshold,
			Enabled:   ac.Enabled,
			// CoreAffinity / CoreCount: worker 线格式无此字段, 恒为零值.
		})
	}
	return computeConfigDigestFromItems(rtspURL, protocol, items, sampleFPS)
}

// computeConfigDigestFromItems 内部实现.
//
//	顺序敏感: url|protocol|sample_fps|ai_configs_json
func computeConfigDigestFromItems(rtspURL, protocol string, items []digestAIConfigItem, sampleFPS int) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|", rtspURL, protocol, sampleFPS)
	aiJSON, _ := json.Marshal(items)
	h.Write(aiJSON)
	return hex.EncodeToString(h.Sum(nil))
}

// digestLocalPrefix 标记"由 worker 本地自算"的摘要.
//
// ★ 为什么需要来源标记 (2026-11-03):
//
//	worker 自算摘要的输入是**线格式** AIConfig, 而线格式**丢掉了**
//	core_affinity / core_count 两个字段 (Hub 的 pkg/worker.AIConfig 没有它们).
//	而 Hub 算摘要用的是 storage.AIConfigItem, **包含**这两个字段.
//
//	⇒ 同��份配置, Hub 算出的摘要与 worker 自算的摘要**可能不同**.
//	(仅当 core_affinity="" 且 core_count=0 时才碰巧相同)
//
//	若不区分来源, 就会出现:
//	  T1: 新版 Hub 下发摘要 "abc..." → worker 存 "abc..."
//	  T2: 旧版 Hub (无摘要) 下发 → worker 自算 "def..." → 与已存的不同
//	  ⇒ 误判配置漂移 ⇒ **反复重建流** (每次 AutoDispatch 都重建一次).
//
//	因此: 本地自算的摘要加 "local:" 前缀, 比对时**只比同源**.
//	  - 已存是 Hub 摘要 ⇒ 只与 Hub 摘要比
//	  - 已存是 local 摘要 ⇒ 只与 local 摘要比
const digestLocalPrefix = "local:"

// localDigestPrefix 给本地自算的摘要加来源标记.
func localDigestPrefix(digest string) string {
	if digest == "" {
		return ""
	}
	return digestLocalPrefix + digest
}

// sameDigestOrigin 判断两个摘要是否来自同一来源.
//
// 只有同源才允许比较 —— 否则会因"来源不同"而误判漂移.
func sameDigestOrigin(a, b string) bool {
	aLocal := len(a) > len(digestLocalPrefix) && a[:len(digestLocalPrefix)] == digestLocalPrefix
	bLocal := len(b) > len(digestLocalPrefix) && b[:len(digestLocalPrefix)] == digestLocalPrefix
	return aLocal == bLocal
}

// digestDrifted 判断"配置是否漂移".
//
// 返回 true 表示**确定**配置变了, 需要重建.
//
// 保守原则: 任何不确定的情况 (任一侧摘要为空、来源不同) 都返回 false.
//
//	误判漂移的代价 (反复重建流, 用户视频中断) 远大于漏判
//	(配置没生效, 用户手动改一次即可触发).
func digestDrifted(stored, incoming string) bool {
	if stored == "" || incoming == "" {
		return false
	}
	if !sameDigestOrigin(stored, incoming) {
		return false
	}
	return stored != incoming
}

// digestFromVTTaskSpec 从持久化的 vt_task_spec 反推配置摘要.
//
// 用途: worker 重启后, DB 里已有 stream 记录但 config_digest 为空 (老记录),
// 此时无法从 Hub 拿到原始 AIConfigs. 但 vt_task_spec 里保存了 task.create 的
// 完整 payload, 里面含 Input.URI / Analysis.TargetFPS / Models —— 可以还原出
// 一个**自洽**的配置视图, 用于后续的自比较基线.
//
// ★ 局限性 (必须如实记录):
//
//	该摘要与 computeConfigDigest 算出的摘要**不可比** (输入源不同:
//	spec 侧是归一化后的 Models, dispatch 侧是原始 AIConfigs).
//	因此它只能作为**同一 stream 自身的前后对比基线**, 不能与 dispatch 侧摘要混用.
//	一旦收到新的 dispatch (带新摘要), 基线立即被替换.
//
// 返回空串表示无法反推 (spec 为空或解析失败).
func digestFromVTTaskSpec(vtTaskSpec string) string {
	if vtTaskSpec == "" {
		return ""
	}
	var cfg visiontask.TaskConfig
	if err := json.Unmarshal([]byte(vtTaskSpec), &cfg); err != nil {
		return ""
	}

	uri := ""
	if cfg.Input != nil {
		uri = cfg.Input.URI
	}
	fps := 0
	if cfg.Analysis != nil {
		fps = cfg.Analysis.TargetFPS
	}

	// 模型集合 → 归一化的 AIConfig 列表 (按 node_id 排序, 保证稳定).
	// 排序是必要的: 顺序不同会算出不同摘要, 而 spec 的 Models 顺序不应影响摘要.
	modelIDs := make([]string, 0, len(cfg.Models))
	modelEnabled := make(map[string]bool, len(cfg.Models))
	for _, m := range cfg.Models {
		modelIDs = append(modelIDs, m.NodeID)
		modelEnabled[m.NodeID] = m.Enabled
	}
	sort.Strings(modelIDs)

	items := make([]digestAIConfigItem, 0, len(modelIDs))
	for _, id := range modelIDs {
		it := digestAIConfigItem{
			Type:    digestTypeForModel(id),
			Enabled: modelEnabled[id],
		}
		switch id {
		case "detector":
			it.ModelID = "yolov8n-k3"
		case "vlm":
			it.ModelID = "fastvlm-k3"
		case "clip":
			it.ModelID = "cn-clip-k3"
		}
		items = append(items, it)
	}

	return computeConfigDigestFromItems(uri, "rtsp", items, fps)
}

// digestTypeForModel 把 vision-taskd 的 model node_id 映射回 AIConfig.Type.
//
// 对应关系来自 convertHubConfig 的 switch:
//
//	"detection"/"yolo"/"object_detection" → detector
//	"vlm"/"visual_language_model"          → vlm
//	"clip"/"image_embedding"                → clip
func digestTypeForModel(nodeID string) string {
	switch nodeID {
	case "detector":
		return "detection"
	case "vlm":
		return "vlm"
	case "clip":
		return "clip"
	default:
		return nodeID
	}
}
