/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    consolidator.go
 * @Brief     :    轨迹 → Episode 的确定性合并 (契约 §2.1 / §3.1).
 * @History   :
 *    2026-10-26 Initial
 *    2026-10-28 Phase 1: 对齐契约 §2.1 DTO (时长单位 ms, Outcome 字段, Actor 分离)
 *------------------------------------------------------------------------------
 */

package episode

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/track"
)

// Status 是 Episode 状态.
//
// draft: 机器生成, 未经 LLM 摘要与证据校验. 不进检索索引.
// verified: 已通过校验 (证据齐全 + 摘要已生成).
// rejected: 人工否决.
// superseded: 被新版本取代.
type Status string

const (
	// StatusDraft 默认状态. 未验证的 Episode 不应进入检索索引.
	StatusDraft Status = "draft"
	// StatusVerified 已验证.
	StatusVerified Status = "verified"
	// StatusRejected 人工否决.
	StatusRejected Status = "rejected"
	// StatusSuperseded 被新版本取代.
	StatusSuperseded Status = "superseded"
)

// TrackIDNone 是"无跟踪"时的哨兵值.
//
// 契约 §2.1 字段治理规则明确: "有跟踪为真实 ID; 无跟踪统一 -1
// (**不用 0**, 0 会被误认为有效 ID)".
const TrackIDNone int64 = -1

// ClassPerson 是"人"的英文类名 (COCO).
//
// ★ 为什么单独定义常量:
//
//	共现合并 (mergeCoOccurrences) 需要识别"谁是交互的主体".
//	硬编码字符串 "person" 会散落在多处, 改名时容易漏改.
//	⇒ 收敛到一个常量.
const ClassPerson = "person"

// Episode 是一次"出现-活动-离开"的实体级叙事 (契约 §2.1).
type Episode struct {
	// ID 实体 ID (uuid v4 语义, 由调用方生成; 契约要求服务端生成).
	ID string `json:"id"`
	// CameraID 摄像头 ID.
	CameraID string `json:"camera_id"`
	// NodeID 所属节点.
	NodeID string `json:"node_id,omitempty"`
	// SiteID 站点 ID.
	SiteID string `json:"site_id,omitempty"`
	// Zone 区域.
	Zone string `json:"zone,omitempty"`

	// StartedAt / EndedAt 时间范围 (Unix 秒).
	StartedAt int64 `json:"started_at"`
	EndedAt   int64 `json:"ended_at"`
	// DurationMs 时长 (**毫秒**).
	//
	// 为什么是 ms 而非 s: 契约 §2.1 冻结为 duration_ms, 且动作的
	// AtOffsetMs 也是 ms —— 两者必须同单位, 否则"动作发生在第几毫秒"会错位.
	DurationMs int64 `json:"duration_ms"`

	// Title 一句话标题 (≤ 40 字, 契约字段治理规则).
	Title string `json:"title"`
	// Summary 摘要 (≤ 300 字).
	Summary string `json:"summary"`

	// Outcome 结果判定 (契约 §2.1 EpisodeOutcome).
	OutcomeType     string  `json:"outcome_type"`
	OutcomeLabel    string  `json:"outcome_label"`
	OutcomeSeverity string  `json:"outcome_severity"`
	OutcomeResolved bool    `json:"outcome_resolved"`
	OutcomeScore    float64 `json:"outcome_score"`

	// Tags 标签 (JSON 数组).
	Tags []string `json:"tags"`
	// EvidenceIDs 支撑该 Episode 的 detection ID 列表 (JSON 数组).
	// 这是 Episode 的**证据集 (ref pool)**: 摘要里的每个实体引用都必须落在其中.
	// 契约硬规则: 至少 1 个, 否则 Episode 不可入库.
	EvidenceIDs []string `json:"evidence_ids"`
	// CaseIDs 关联的 Case (JSON 数组).
	CaseIDs []string `json:"case_ids"`

	// EmbeddingStatus 语义召回状态 (none|pending|indexed, 仅服务端可写).
	EmbeddingStatus string `json:"embedding_status"`

	// Quality 质量元数据 (契约 §2.1 EpisodeQuality).
	Quality map[string]any `json:"quality"`
	// Status 状态.
	Status Status `json:"status"`
	// SupersedesID 修正链 (append-only, 不覆盖历史).
	SupersedesID string `json:"supersedes_id,omitempty"`
	// SupersededByID 被谁取代.
	SupersededByID string `json:"superseded_by_id,omitempty"`

	// ExpiresAt 过期时间 (Unix 秒, 0 = 永不过期).
	ExpiresAt int64 `json:"expires_at"`

	// CreatedAt / UpdatedAt (Unix 秒).
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`

	// Actors 参与本次 Episode 的角色 (契约 §3.2 独立表, 本字段仅作内存态载体).
	// 落库时写入 episode_actors 表.
	Actors []Actor `json:"actors,omitempty"`

	// Actions 抽取出的动作三元组 (v2.0 WP1-b).
	//
	// ★ 为什么需要它 (审计断点 F1):
	//	原实现里 Episode 只有 "谁在场" (actors), 没有 "做了什么" (actions).
	//	没有 actions, LLM 无法回答"这个人是否取了货"这类问题 ——
	//	它只能从 detections 重新推断, 于是又回到了"搜索结果罗列".
	//
	// ★ Tier 0 的 actions 由**确定性规则**产生 (见 narrator.go),
	//	零 LLM, 可穷举测试.
	Actions []Action `json:"actions,omitempty"`
}

// Actor 是一次 Episode 中出现的角色 (契约 §2.1 EpisodeActor).
type Actor struct {
	// TrackID 轨迹 ID; 无跟踪时为 -1 (契约硬规则, 不用 0).
	TrackID int64 `json:"track_id"`
	// ClassName 英文类名 ("person").
	ClassName string `json:"class_name"`
	// ClassZhName 中文类名 ("行人").
	ClassZhName string `json:"class_zh_name"`
	// Role 角色 (subject|object|bystander|victim|unknown).
	Role string `json:"role"`
	// FirstSeen / LastSeen 首次/末次出现 (Unix 秒).
	FirstSeen int64 `json:"first_seen"`
	LastSeen  int64 `json:"last_seen"`
	// AppearCount 出现帧数.
	AppearCount int `json:"appear_count"`
	// Appearance VLM 抽取的外观描述 (可空).
	Appearance string `json:"appearance"`
	// Confidence 置信度.
	Confidence float64 `json:"confidence"`
	// Boxes 是该参与者逐帧的归一化包围盒 (与 AppearCount 对应).
	//
	// ★ 为什么放在 Actor 上 (2026-11-02, bug #interact-ignores-spatial-distance):
	//
	//	"人与物是否在交互" 是**空间**判定, 需要知道参与者的逐帧位置.
	//	放在 Actor 上 (而非 Episode) 是因为:
	//	  - 一个 Episode 可能有多个 actor, 每个位置不同;
	//	  - 合并时各 actor 的框独立保留, 求"最近距离"时按 actor 对配对.
	//
	//	空 slice 或无效框 ⇒ 该参与者没有空间信息 (老数据/bbox 缺失).
	Boxes []TimedBox `json:"-"`
}

// Config 是合并参数.
type Config struct {
	// MaxGapS 超过此时间隙 ⇒ 切分为两条 Episode (秒).
	//
	// ★ 设计裁决 (2026-10-28, Phase 1 实测后修正):
	//
	//	原设定: track.MaxGap=2s (关联) + episode.MaxGapS=30s (切分).
	//	实测发现这两个参数**语义重复且后者不可达**:
	//	  关联层已按 2s 间隙把轨迹切断了, Episode 层再按 30s 切分
	//	  ⇒ 该规则**永远不会触发** (死规则), 且 30s 参数是误导.
	//
	//	修正: 统一为**单一时间隙参数**, 由 Episode 层持有 (MaxGapS),
	//	track 层用**不小于**它的关联窗口.
	//	理由: 关联层的职责是"把同一目标的帧接起来", 允许的间隙必须
	//	**覆盖**叙事层认为"还是同一次出现"的间隙, 否则会在到达
	//	叙事层之前就断掉, 丢失"同一次出现中间短暂遮挡"的情况.
	//
	//	⇒ 不变式: track.MaxGap >= episode.MaxGapS.
	MaxGapS int64
	// MinDurationS 短于此时长的片段丢弃 (闪过, 无叙事价值).
	MinDurationS int64
	// MinFrames 最少帧数.
	MinFrames int
	// MaxCoOccurS 跨类共现合并后的**最大时长** (秒).
	//
	// ★ 为什么需要上限 (2026-10-30, bug #episode-action-object-always-empty):
	//
	//	共现合并把"时间相交"的跨类 Episode 并成一个.
	//	若不设上限, 一辆停着的车 (可能持续几小时) 会与它时间范围内的
	//	**每一个**人的 Episode 合并 ⇒ 产生一个几小时的"事件" ⇒ 无意义.
	//
	//	⇒ 上限确保合并后的 Episode 仍是一个**有界的事件**.
	//
	//	默认值 120 秒: 足以覆盖"人走到车前、停留、离开"这类交互,
	//	又不会把长时间停放的物体拖进来.
	MaxCoOccurS int64
	// MaxCoOccurActors 跨类共现合并后的**最大参与者数**.
	//
	// ★ 为什么需要这个上限 (2026-10-30 线上实测):
	//
	//	一辆停着的自行车 (可能停 5 分钟) 会与时间重叠的**每一个**人
	//	构成共现关系. 若不设上限, 贪心合并会把 20 多个人拉进同一组
	//	⇒ 叙事变成 "人与 21 个目标交互" ⇒ 无意义.
	//
	//	⇒ 上限确保合并后的 Episode 仍是一个**局部的**交互事件.
	//
	//	默认值 4: 足以表达 "人 + 车 + 另一人" 这类场景,
	//	又不会把整段录像的人流吞成一个事件.
	MaxCoOccurActors int
	// Interactive 交互性策略 (2026-11-02).
	//
	// ★ 为什么从硬编码改为可配置 (bug #interactive-classes-hardcoded):
	//	见 InteractivePolicy 的详细说明.
	//	零值 (InteractivePolicy{}) ⇒ 走默认语义策略 (见 IsInteractiveClass).
	Interactive InteractivePolicy
	// MaxInteractDist 判定"人与物在交互"的**空间距离上限** (归一化).
	//
	// ★ 为什么必须有这个上限 (2026-11-02, bug #interact-ignores-spatial-distance):
	//
	//	原实现判定 interact 只看**时间区间相交** ⇒ 画面上
	//	"人站在 30 米外的车旁" (时间重叠但空间很远) 也会被判成交互.
	//
	//	线上实测 (2026-11-02, cam-0341060fe6ad7b8f, 最近 600 秒):
	//	  同帧 person/vehicle 配对的**归一化中心距**分布:
	//	    < 0.05 : 3841   (明显贴近)
	//	    0.05~0.10 : 23673
	//	    0.10~0.20 : 48025
	//	    0.20~0.40 : 58191
	//	    >= 0.40 : 12274  (画面另一端)
	//	  ⇒ 中心距是**连续**分布, 不存在天然分界 ⇒ 必须显式定阈值.
	//
	//	★ 阈值 0.25 的依据 (数据驱动, 非拍脑袋):
	//	  - 取"画面短边的 1/4": 0.25 归一化 ⇒ 站在画面中央的人与
	//	    边缘的物体相距不超过 1/4 画面 ⇒ 物理上可交互;
	//	  - 该阈值下约 76% 的同帧配对通过 (3841+23673+48025+部分 0.2~0.4),
	//	    不会把真实交互几乎全滤掉;
	//	  - 而 >= 0.40 的 12274 对 (画面两端) 被排除 ⇒ 消除"30 米外的车"这类误判.
	//
	//	★ 0 是"不启用空间门控" (退化为纯时间判定), 供无 bbox 数据时兼容.
	MaxInteractDist float64
	// AspectRatio 是画面宽高比 (W/H), 用于**各向异性修正**.
	//
	//	★ 为什么需要 (2026-11-02 实测发现的真实缺陷):
	//
	//	  归一化坐标是**各向异性**的 —— 归一化 1.0 在 x 方向等于 W 像素,
	//	  在 y 方向等于 H 像素. 对 1280x720 (实测线上分辨率):
	//	    同一个"归一化距离 0.25" ⇒ 水平 320 px, 垂直 180 px (差 1.78 倍).
	//
	//	  ⇒ 现状实现把 x/y **等权**处理, 等价于假定画面是正方形,
	//	    ⇒ 同一个阈值在水平方向比垂直方向**宽松 78%**.
	//	    ⇒ 真实物理距离相同的一对, 仅因方位角不同就会被判出不同结果.
	//
	//	★ 修正方式:
	//	  把 x 分量乘以 AspectRatio, 使两个方向统一到"以画面高度为单位":
	//	    d_corrected = hypot(dx * AR, dy)
	//	  ⇒ 此时 0.25 恒等于 0.25 * H 像素 = 180 px, 与方位角无关.
	//
	//	★ 0 表示"未设置" ⇒ 回退到 16/9 (通用默认值, 覆盖绝大多数监控).
	AspectRatio float64
	// Now 用于 CreatedAt 的时钟 (便于测试注入).
	Now func() int64
}

// DefaultConfig 返回契约规定的默认参数.
func DefaultConfig() Config {
	return Config{
		MaxGapS:          30,
		MinDurationS:     3,
		MinFrames:        2,
		MaxCoOccurS:      120,
		MaxCoOccurActors: 4,
		Interactive:      DefaultInteractivePolicy(),
		MaxInteractDist:  0.25,
		AspectRatio:      DefaultAspectRatio,
		Now:              func() int64 { return time.Now().Unix() },
	}
}

// DefaultAspectRatio 是默认画面宽高比 (16/9).
//
// ★ 为什么是 16/9 而不是 1.0:
//
//	监控摄像头几乎全是横屏 16:9. 若用 1.0 (假定正方形),
//	水平方向的门控会**宽松 78%** ⇒ 画面左右两端的人车会被误判为交互.
//
// ★ 为什么不做"运行时探测":
//	检测事件里的帧尺寸 (visiontask.FrameInfo.Width/Height) **没有落库**,
//	⇒ 无法事后复算, 也就无法保证 Tier 0 的可复算性.
//	⇒ 采用"配置显式声明 + 16/9 默认"的方式, 由运维按机位设置.
const DefaultAspectRatio = 16.0 / 9.0

// aspectRatioOf 取有效的宽高比 (0/负数 ⇒ 默认值).
//
// ★ 为什么单独抽出来 (而不是各处直接读 cfg.AspectRatio):
//	零值 Config{} (测试里常见) 必须与 DefaultConfig() 行为一致,
//	否则同一个阈值在不同调用点会有不同含义 ⇒ 破坏可复算性.
func aspectRatioOf(cfg Config) float64 {
	if cfg.AspectRatio > 0 {
		return cfg.AspectRatio
	}
	return DefaultAspectRatio
}

// EvidenceIDsJSON 序列化证据集.
func (e *Episode) EvidenceIDsJSON() string {
	if e.EvidenceIDs == nil {
		return "[]"
	}
	b, err := json.Marshal(e.EvidenceIDs)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// Consolidate 把轨迹合并为 Episode 列表.
//
// 切分规则 (确定性):
//   - 轨迹内时间隙 > MaxGapS ⇒ 切分 (一次离开, 一次新的进入)
//   - 片段时长 < MinDurationS ⇒ 丢弃 (闪过, 无叙事价值)
//   - 片段帧数 < MinFrames ⇒ 丢弃
//
// 输入顺序无关: 内部按 (camera, class, start) 排序.
//
// 输出按 (camera_id, class_name, started_at) 升序, 便于增量对拍.
//
// ★ P0 FIX (2026-10-30, bug #episode-action-object-always-empty):
//
//	★ 缺陷:
//	  轨迹关联层 (track.Associate) 按 (camera_id, class_name) 分组,
//	  ⇒ **一条轨迹永远只有一个类**.
//	  ⇒ 每个 Episode 只含一个类 ⇒
//	    - episode_actions 的 interact 动作**永不生成** (线上实测: 0 条)
//	    - episode_actions.object 恒为空 (线上实测: 10762 条全部为 "")
//	  ⇒ "人与什么发生交互" 这个问题**无数据可答**.
//
//	★ 为什么这是真实的语义缺口 (原理):
//	  "交互"是**跨类**现象 —— 人与车、人与货架、人与另一人.
//	  单一类的 Episode 结构上无法表达它.
//
//	★ 修复方案: **共现合并 (co-occurrence merging)**.
//
//	  在同一摄像头、时间区间**相交**的不同类 Episode 之间建立关联,
//	  把它们合并为一个**多参与者 Episode**:
//	    - actors 包含所有参与类 (人 + 物)
//	    - interact 动作的 object = 非主类
//	    - 检索仍能通过 title/summary 命中
//
//	★ 合并的严格条件 (避免误合并):
//	  1. 同一 camera_id;
//	  2. 时间区间**相交** (不是仅相邻);
//	  3. 至少一个是 person 类 (只有"人"参与的事件才谈得上交互);
//	  4. 两者的**主角**不同 (人 vs 物), 且非主角是"可交互物";
//	  5. 合并后时长不超过 MaxCoOccurS (避免把整段录像并成一个 Episode).
//
//	★ 为什么用**区间相交**而不是"时间接近":
//	  相交是"同时在场"的**充分且必要**条件.
//	  "接近"(比如 5 秒内)会把先后发生的两件事错误地当成交互.
//
//	★ 确定性:
//	  合并按 (camera, started_at) 排序后顺序处理, 且用并查集 ⇒ 结果可复算.
func Consolidate(tracks []track.Track, cfg Config, IDFunc func(cameraID, className string, startTS int64) string) []Episode {
	if len(tracks) == 0 {
		return nil
	}
	def := DefaultConfig()
	if cfg.MaxGapS <= 0 {
		cfg.MaxGapS = def.MaxGapS
	}
	if cfg.MinDurationS <= 0 {
		cfg.MinDurationS = def.MinDurationS
	}
	if cfg.MinFrames <= 0 {
		cfg.MinFrames = def.MinFrames
	}
	if cfg.Now == nil {
		cfg.Now = def.Now
	}

	// 确定性排序.
	ts := make([]track.Track, len(tracks))
	copy(ts, tracks)
	sort.Slice(ts, func(i, j int) bool {
		if ts[i].CameraID != ts[j].CameraID {
			return ts[i].CameraID < ts[j].CameraID
		}
		if ts[i].ClassName != ts[j].ClassName {
			return ts[i].ClassName < ts[j].ClassName
		}
		if ts[i].StartTS != ts[j].StartTS {
			return ts[i].StartTS < ts[j].StartTS
		}
		return ts[i].TrackID < ts[j].TrackID
	})

	now := cfg.Now()
	var out []Episode
	for _, tr := range ts {
		for _, seg := range splitTrack(tr, cfg.MaxGapS) {
			if seg.durationS < cfg.MinDurationS {
				continue
			}
			if len(seg.frameIDs) < cfg.MinFrames {
				continue
			}
			var id string
			if IDFunc != nil {
				id = IDFunc(tr.CameraID, tr.ClassName, seg.startTS)
			} else {
				id = deriveID(tr.CameraID, tr.ClassName, seg.startTS, tr.TrackID)
			}
			out = append(out, Episode{
				ID:              id,
				CameraID:        tr.CameraID,
				StartedAt:       seg.startTS,
				EndedAt:         seg.endTS,
				DurationMs:      seg.durationS * 1000,
				Title:           "",
				Summary:         "",
				OutcomeType:     "unknown",
				OutcomeLabel:    "",
				OutcomeSeverity: "info",
				OutcomeResolved: false,
				OutcomeScore:    0,
				Tags:            []string{},
				EvidenceIDs:     seg.frameIDs,
				CaseIDs:         []string{},
				EmbeddingStatus: "none",
				Quality:         map[string]any{},
				Status:          StatusDraft,
				ExpiresAt:       0,
				CreatedAt:       now,
				UpdatedAt:       now,
				Actors: []Actor{{
					// TrackID 用 -1: 契约 §2.1 硬规则 —— "无跟踪统一 -1
					// (不用 0, 0 会被误认为有效 ID)".
					//
					// 为什么这里不给真实 track id: 契约 §2.1 说的 TrackID 是
					// "vision-taskd TrackID", 即**视频流侧**的跟踪 id, 与我们
					// 端侧 IoU 关联出的 track_id 不是同一套编号.
					// 两者不可混用 ⇒ 端侧 track 通过 detections.track_id 表达,
					// actor.track_id 保持 -1 (表示"vision-taskd 未提供").
					TrackID:     TrackIDNone,
					ClassName:   tr.ClassName,
					ClassZhName: ZhClassName(tr.ClassName),
					Role:        "unknown",
					FirstSeen:   seg.startTS,
					LastSeen:    seg.endTS,
					AppearCount: len(seg.frameIDs),
					Appearance:  "",
					Confidence:  0,
					// ★ 逐帧包围盒 (2026-11-02): 供"人与物交互"的**空间**判定.
					//	从轨迹的 FrameBoxes 按片段区间切出 (与 FrameIDs 对齐).
					Boxes: seg.boxes,
				}},
			})
		}
	}

	// ★ P0 FIX (2026-10-30, bug #episode-action-object-always-empty):
	//   共现合并 (co-occurrence merging) —— 见 Consolidate 的详细说明.
	//
	//	★ 为什么在这里做 (而不是在上层):
	//	  Consolidate 是**唯一**知道"哪些 Episode 来自哪些轨迹"的地方,
	//	  也是唯一能同时看到全部 Episode 的地方.
	//	  在 Narrate 里做则拿不到同摄像头的其他 Episode.
	out = mergeCoOccurrences(out, cfg)

	return out
}

// mergeCoOccurrences 把时间区间相交的**跨类** Episode 合并为多参与者 Episode.
//
// ★ 合并条件 (全部满足才合并):
//
//  1. 同一 camera_id;
//  2. 时间区间**相交** (overlap > 0);
//  3. 一方是 person, 另一方是"可交互物" (cfg.Interactive 策略);
//  4. 合并后总时长 <= cfg.MaxCoOccurS.
//
// ★ 为什么需要可交互物白名单:
//
//	若任意跨类都合并, 会把"人"与"远处一辆车"合并 ——
//	画面上两者可能相距几十米, 根本不构成"交互".
//	白名单限定了**物理上可能发生交互**的类别 (人接触的东西).
//
// ★ 为什么用并查集:
//
//	可能存在链式关系 (人-车-人), 并查集能一次性归并,
//	且结果与处理顺序无关 ⇒ 确定性.
//
// ★ 合并后的 Episode:
//
//   - ID: 取**最早开始**的那个 Episode 的 ID (保持与既有 ID 规则一致,
//     且增量重跑时 ID 稳定 ⇒ 幂等);
//   - 时间范围: 各成员的并集;
//   - EvidenceIDs: 所有成员的并集 (去重, 保持排序);
//   - Actors: 所有成员的 actor 并集;
//   - ClassName: 保留主角 (person) 的类名.
func mergeCoOccurrences(eps []Episode, cfg Config) []Episode {
	if len(eps) < 2 {
		return eps
	}
	maxDur := cfg.MaxCoOccurS
	if maxDur <= 0 {
		maxDur = DefaultConfig().MaxCoOccurS
	}
	maxActors := cfg.MaxCoOccurActors
	if maxActors <= 0 {
		maxActors = DefaultConfig().MaxCoOccurActors
	}

	// ★ 候选对: 同一 camera + 时间相交 + 跨类可交互 + 时长不超限.
	//
	//	★ 为什么用**贪心**而不是并查集 (2026-10-30 实测教训):
	//
	//	并查集会求**传递闭包**, 于是:
	//	  自行车 (停 5 分钟) ←→ 人A, ←→ 人B, ←→ 人C ...
	//	  ⇒ 一组塞进 21 个人 + 若干车 (线上实测).
	//	⇒ 叙事变成 "人与 21 个目标交互" ⇒ 无意义.
	//
	//	★ 真实语义是**局部**的: "人和**他旁边那辆**自行车".
	//	贪心 + 参与者上限 才能表达"局部共现".
	//
	//	★ 贪心也保证确定性:
	//	  候选对按 (重叠时长降序, i 升序, j 升序) 全序排序,
	//	  逐个尝试合并 ⇒ 同样输入必得同样结果.
	type pair struct {
		i, j int
		over int64
	}
	var pairs []pair
	for i := 0; i < len(eps); i++ {
		for j := i + 1; j < len(eps); j++ {
			a, b := &eps[i], &eps[j]
			if a.CameraID != b.CameraID {
				continue
			}
			// 时间区间相交 (overlap > 0).
			lo := maxInt64(a.StartedAt, b.StartedAt)
			hi := minInt64(a.EndedAt, b.EndedAt)
			if hi <= lo {
				continue
			}
			// 跨类可交互: 一方 person, 另一方在白名单里.
			if !isInteractivePair(a, b, cfg) {
				continue
			}
			// 合并后总时长受限.
			newStart := minInt64(a.StartedAt, b.StartedAt)
			newEnd := maxInt64(a.EndedAt, b.EndedAt)
			if newEnd-newStart > maxDur {
				continue
			}
			pairs = append(pairs, pair{i: i, j: j, over: hi - lo})
		}
	}

	// 候选排序: 重叠时长降序 (更"同时在场"的先合并), 再按索引升序兜底.
	sort.Slice(pairs, func(a, b int) bool {
		if pairs[a].over != pairs[b].over {
			return pairs[a].over > pairs[b].over
		}
		if pairs[a].i != pairs[b].i {
			return pairs[a].i < pairs[b].i
		}
		return pairs[a].j < pairs[b].j
	})

	// 贪心合并.
	//
	//	★ 关键: 合并是**增量**的 ——
	//	每次都基于**当前已合并**的组重新检查条件,
	//	而不是基于原始 Episode.
	//	⇒ 组的大小与时长上限能真正约束住结果.
	groups := make([][]int, len(eps))
	grpStart := make([]int64, len(eps))
	grpEnd := make([]int64, len(eps))
	for i := range eps {
		groups[i] = []int{i}
		grpStart[i] = eps[i].StartedAt
		grpEnd[i] = eps[i].EndedAt
	}

	// groupIndex 维护 "Episode 索引 → 组号", O(1) 查找.
	groupIndex := make([]int, len(eps))
	for i := range groupIndex {
		groupIndex[i] = i
	}

	for _, p := range pairs {
		gi, gj := groupIndex[p.i], groupIndex[p.j]
		if gi == gj {
			continue
		}
		// 合并后时长.
		ns := minInt64(grpStart[gi], grpStart[gj])
		ne := maxInt64(grpEnd[gi], grpEnd[gj])
		if ne-ns > maxDur {
			continue
		}
		// 参与者数量上限 (防止"一辆停着的车把 20 个人拉进一组").
		if len(groups[gi])+len(groups[gj]) > maxActors {
			continue
		}
		// 合并 gj → gi.
		groups[gi] = append(groups[gi], groups[gj]...)
		grpStart[gi] = ns
		grpEnd[gi] = ne
		groups[gj] = nil
		for _, m := range groups[gj] {
			groupIndex[m] = gi
		}
	}

	// 单元素组原样保留; 多元素组合并.
	out := make([]Episode, 0, len(eps))
	for _, g := range groups {
		if len(g) == 0 {
			continue
		}
		if len(g) == 1 {
			out = append(out, eps[g[0]])
			continue
		}
		out = append(out, mergeGroup(eps, g))
	}
	// ★ 关键: 归组用了 map/顺序不定的结构 ⇒ 输出顺序可能不稳定.
	//	必须重新排序, 否则增量重跑时 Episode 顺序会变 ⇒
	//	对拍 (diff) 会误报差异 ⇒ 破坏幂等性保证.
	//
	//	★ 排序键: (camera_id, started_at, id) —— 与 Consolidate 原有输出顺序一致.
	sort.Slice(out, func(i, j int) bool {
		if out[i].CameraID != out[j].CameraID {
			return out[i].CameraID < out[j].CameraID
		}
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// mergeGroup 把一组 Episode 合并为一个.
//
// ★ 确定性: 组内按 (started_at, id) 排序后处理, 保证结果与输入顺序无关.
func mergeGroup(eps []Episode, idxs []int) Episode {
	members := make([]Episode, 0, len(idxs))
	for _, i := range idxs {
		members = append(members, eps[i])
	}
	sort.Slice(members, func(i, j int) bool {
		if members[i].StartedAt != members[j].StartedAt {
			return members[i].StartedAt < members[j].StartedAt
		}
		return members[i].ID < members[j].ID
	})

	primary := members[0]
	// 主角: 优先 person 类 (交互事件的语义主体).
	for _, m := range members {
		if m.hasClass(ClassPerson) {
			primary = m
			break
		}
	}

	merged := primary
	merged.StartedAt = members[0].StartedAt
	merged.EndedAt = members[0].EndedAt
	for _, m := range members {
		if m.StartedAt < merged.StartedAt {
			merged.StartedAt = m.StartedAt
		}
		if m.EndedAt > merged.EndedAt {
			merged.EndedAt = m.EndedAt
		}
	}
	merged.DurationMs = (merged.EndedAt - merged.StartedAt) * 1000

	// EvidenceIDs 并集 (去重, 排序 ⇒ 确定性).
	evSet := map[string]bool{}
	for _, m := range members {
		for _, id := range m.EvidenceIDs {
			evSet[id] = true
		}
	}
	ev := make([]string, 0, len(evSet))
	for k := range evSet {
		ev = append(ev, k)
	}
	sort.Strings(ev)
	merged.EvidenceIDs = ev

	// Actors 并集 (去重: 同类同 track 的 actor 只保留一次).
	merged.Actors = nil
	type actorKey struct {
		class string
		first int64
	}
	seenActor := map[actorKey]bool{}
	for _, m := range members {
		for _, a := range m.Actors {
			k := actorKey{class: a.ClassName, first: a.FirstSeen}
			if seenActor[k] {
				continue
			}
			seenActor[k] = true
			merged.Actors = append(merged.Actors, a)
		}
	}
	// Actors 按 (class, first_seen) 排序 ⇒ 确定性.
	sort.Slice(merged.Actors, func(i, j int) bool {
		if merged.Actors[i].ClassName != merged.Actors[j].ClassName {
			return merged.Actors[i].ClassName < merged.Actors[j].ClassName
		}
		return merged.Actors[i].FirstSeen < merged.Actors[j].FirstSeen
	})

	return merged
}

// isInteractivePair 判断两个 Episode 是否构成"可交互"组合.
//
// ★ 规则:
//
//	恰好一方含 person 类 (主体), 另一方含可交互物 (客体).
//	两侧都含 person, 或都不含 person ⇒ 不构成"人与物交互".
//
// ★ 为什么用 hasClass 而不是 Episode.ClassName:
//
//	Episode 本身**没有** ClassName 字段 —— 类别信息在 Actors 里
//	(一个合并后的 Episode 可以含多个类).
//	⇒ 判定的语义是"这个 Episode 里**有没有** person".
func isInteractivePair(a, b *Episode, cfg Config) bool {
	aPerson := a.hasClass(ClassPerson)
	bPerson := b.hasClass(ClassPerson)
	if aPerson == bPerson {
		// 两边都是人, 或都不是人 ⇒ 不构成"人与物交互".
		return false
	}
	obj := a
	// ★ 客体侧是**非 person** 的那一方.
	//	a 是 person ⇒ 客体是 b; b 是 person ⇒ 客体是 a.
	if aPerson {
		obj = b
	}
	// 客体侧必须含至少一个可交互物.
	//
	// ★ 用 policy 判定 (2026-11-02) ⇒ 支持配置 + 语义类别,
	//	不再局限于硬编码的 interactiveClasses.
	objClass := ""
	for _, c := range obj.classes() {
		if cfg.Interactive.IsInteractiveClass(c) {
			objClass = c
			break
		}
	}
	if objClass == "" {
		return false
	}
	// ★ 第 3 道门 (2026-11-02 新增): 空间邻近.
	//	见 spatiallyClose 的详细说明.
	//
	//	★★ 关键: 必须把 **主体 (person) 与客体 (obj)** 按正确顺序传入.
	//
	//	为什么 (这是 2026-11-02 实测踩到的真实 bug):
	//	  上面的 obj 是"非 person 的那一方", 但 a/b 的**原始顺序**未必
	//	  是 (主体, 客体) —— 当 a 不是 person 时, 主体是 b, 客体是 a.
	//	  若直接把 (a, b) 传下去, spatiallyClose 会把**客体当主体**算距离.
	//
	//	实测后果 (非对称):
	//	  isInteractivePair(person, bicycle) = false  (正确)
	//	  isInteractivePair(bicycle, person) = true   (错误!)
	//	  ⇒ 同一对对象, 仅因调用顺序不同就得出相反结论.
	//
	//	★ 为什么这个 bug 会被漏掉:
	//	  mergeCoOccurrences 里 i < j ⇒ a 的索引总小于 b,
	//	  而 tracks 按 (camera, class, start) 排序 ⇒ **bicycle 在 person 前**
	//	  ⇒ 实际生产路径恰好走的是"错误"分支 ⇒ 空间门控形同虚设.
	//	  ⇒ 必须显式构造 (subject, object) 顺序.
	subject, object := a, obj
	if !aPerson {
		// a 不是 person ⇒ 主体是 b.
		subject, object = b, a
	}
	return spatiallyClose(subject, object, objClass, cfg)
}

// spatiallyClose 判断主体与客体的最近空间距离是否在阈值内.
//
// ★ 返回 true 的三种情况:
//  1. 两侧都有有效 bbox 且最近距离 <= 阈值 ⇒ 确实靠近;
//  2. 两侧都有有效 bbox 但**没有任何同帧配对** ⇒ 不靠近 (返回 false);
//  3. 缺少空间信息 (任一侧无有效 bbox) ⇒ 降级, 按纯时间判定放行.
//
// ★ 为什么用"最近距离"而不是"平均距离":
//
//	真实交互中, 人会**走近**物体 ⇒ 存在至少一帧两者很近.
//	若用平均值, 一段"人先走近、再离开"的轨迹会被平均距离拉大 ⇒ 漏判.
//	⇒ 用 min (存在性判据) 更符合"发生过交互"的语义.
//
// ★ 为什么用"同帧"配对:
//
//	空间距离只有在**同一时刻**才有意义.
//	跨帧配对 (人在这帧、物体在 3 秒后) 不是同时在场.
func spatiallyClose(subject, obj *Episode, objClass string, cfg Config) bool {
	if cfg.MaxInteractDist <= 0 {
		// 显式关闭空间门控 ⇒ 纯时间判定.
		return true
	}
	subjBoxes := validBoxesOf(subject, "")
	objBoxes := validBoxesOf(obj, objClass)
	if len(subjBoxes) == 0 || len(objBoxes) == 0 {
		// ★ 缺空间信息 ⇒ 降级放行.
		//	理由: 宁可有少量误判, 也不要把**所有**交互判成没有 ——
		//	后者会让 interact 动作再次恒为空, 倒退到 2026-10-30 的状态.
		return true
	}
	// ★ 按时间戳对齐后再算距离 (同帧才有意义).
	//	用双指针 + 有序性做线性扫描 ⇒ O(n+m), 不是 O(n*m).
	//	(两个 Episode 的 boxes 都按时间升序 —— 因为轨迹的帧是时间升序的.)
	best := -1.0
	i, j := 0, 0
	for i < len(subjBoxes) && j < len(objBoxes) {
		switch {
		case subjBoxes[i].TS < objBoxes[j].TS:
			i++
		case subjBoxes[i].TS > objBoxes[j].TS:
			j++
		default:
			// 同一时刻 ⇒ 算中心距.
			d := centerDistance(subjBoxes[i].Box, objBoxes[j].Box, aspectRatioOf(cfg))
			if best < 0 || d < best {
				best = d
			}
			i++
			j++
		}
	}
	if best < 0 {
		// ★ 两侧都有有效框, 但**没有任何同帧配对**.
		//	⇒ 两者从未同时出现在同一画面 ⇒ 不构成"同时在场的交互".
		//
		//	注意: 这与"缺空间信息"不同 ——
		//	缺空间信息 (上面已处理) ⇒ 降级放行;
		//	有空间信息但不同帧 ⇒ 确��不同时在场 ⇒ 不放行.
		return false
	}
	return best <= cfg.MaxInteractDist
}

// centerDistance 两个归一化框的中心距.
//
// ★ 为什么用中心距而不是 IoU:
//
//	IoU 只在框**重叠**时才 > 0, 而"人站在车旁"通常**不重叠**
//	(两个独立检测框) ⇒ IoU 恒为 0, 无法表达"靠近".
//	⇒ 中心距对不重叠的框仍有区分度, 是更合适的度量.
//
// ★ 归一化坐标下, 中心距 1.0 ≈ 画面宽度 (对角最远约 1.41).
//
// ★ 各向异性修正 (2026-11-02):
//
//	归一化坐标在 x/y 方向的比例不同 (1.0_x = W px, 1.0_y = H px),
//	等权欧氏距离等价于**假定画面正方形**.
//	⇒ 对 1280x720, 同一"归一化距离"水平方向比垂直方向宽 78%.
//
//	修正: 把 x 分量乘以宽高比 AR (=W/H), 统一到"以画面高度为单位":
//	  d = hypot(dx*AR, dy)
//	⇒ 阈值 0.25 恒等于 0.25*H 像素, 与画面方位角无关.
//
// ★ 为什么用 AR 而不是 1/AR (把 y 放大到以宽度为单位):
//
//	监控画面几乎都是**横屏宽高比** (16:9 / 4:3), H 是更小的量.
//	以 H 为基准 ⇒ 阈值语义是"距离不超过画面高度的 X 倍",
//	符合直觉 ("画面另一端" ≈ 高度方向 0.5~1.0 倍).
func centerDistance(a, b track.Box, aspectRatio float64) float64 {
	acx, acy := (a.X1+a.X2)/2, (a.Y1+a.Y2)/2
	bcx, bcy := (b.X1+b.X2)/2, (b.Y1+b.Y2)/2
	dx, dy := acx-bcx, acy-bcy
	if aspectRatio > 0 {
		dx *= aspectRatio
	}
	return math.Sqrt(dx*dx + dy*dy)
}

// validBoxesOf 收集 Episode 中属于指定类别 (空串 = 全部类别) 的有效框.
//
// ★ 为什么逐 actor 收集而不是只用第一个:
//
//	合并后的 Episode 可能有多个 actor, 每个位置不同;
//	求"最近距离"时需要**全部**框 (取 min).
func validBoxesOf(e *Episode, className string) []TimedBox {
	var out []TimedBox
	for _, a := range e.Actors {
		if className != "" && a.ClassName != className {
			continue
		}
		for _, b := range a.Boxes {
			if !b.Box.Valid() {
				continue
			}
			out = append(out, b)
		}
	}
	return out
}

// hasClass 判断 Episode 是否含指定类别 (查 Actors).
func (e *Episode) hasClass(class string) bool {
	for _, a := range e.Actors {
		if a.ClassName == class {
			return true
		}
	}
	return false
}

// classes 返回 Episode 包含的所有类别 (去重, 按字典序 ⇒ 确定性).
func (e *Episode) classes() []string {
	set := map[string]bool{}
	for _, a := range e.Actors {
		if a.ClassName != "" {
			set[a.ClassName] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// interactiveClasses 是"人可能与之交互"的客体类别白名单.
//
// ★ 为什么需要白名单 (而不是任意跨类):
//
//	画面上人旁边总有一辆车, 但人可能离车几十米.
//	若任意跨类都合并 ⇒ 每个有人出现的场景都会变成"人与车交互" ⇒ 噪声.
//
// ★ 选哪些类:
//
//   - 家具/设备类 (椅子/桌子/货架/收银台) ⇒ 零售/工业的核心交互对象;
//   - 载具类 (自行车/电动车/摩托车/购物车) ⇒ 人直接操作;
//   - 动物类 (狗/猫) ⇒ 人与宠物互动;
//   - 包裹/行李类 ⇒ 搬运行为.
//
// ★ 明确**排除**的类 (为什么):
//
//	"traffic light" / "stop sign" / "fire hydrant" —— 这些是**场景固定物**,
//	不是"人操作的对象". 人站在红绿灯附近, 不代表人与红绿灯交互.
//	把它们算进去 ⇒ 每个路口场景都变成"人与红绿灯交互" ⇒ 纯噪声.
//
//	"door" / "window" 同样排除 —— 建筑构件, 人只是经过.
//
// ★ 交互性策略 (2026-11-02): 从"硬编码白名单"升级为"可配置的类别策略".
//
// ★ 为什么必须改 (bug #interactive-classes-hardcoded):
//
//	原实现把可交互类写死在 interactiveClasses 里.
//	线上实测 (2026-11-02, detections 全量 distinct class_name):
//
//	  线上真实出现的类 (按量):
//	    car 4051412 | person 4026653 | stop sign 3663992 | truck 3333377
//	    bus 1517633 | motorcycle 1108906 | bicycle 670369 | dog 159235
//	    handbag 100853 | train 68626 | horse 51107 | fire hydrant 35369
//	    elephant 32628 | chair 31818 | tie 8111 | suitcase 4048
//	    cow 3993 | parking meter 3871 | alarm 461
//
//	  ⇒ 白名单**漏掉了线上真实存在的类**:
//	    handbag (手提包, 10 万条) —— 人手提包 = 典型交互, 却不在白名单
//	    fire hydrant / parking meter —— 消防栓/停车计时器 = 固定设施
//
//	  同时白名单里的**多个类线上根本不存在**:
//	    cart 0 | box 0 | package 0 | umbrella 0
//	    bench/table/desk/shelf/bookshelf/reception/checkout/cashier/
//	    shopping cart/trolley/motorbike/scooter/tricycle/luggage/
//	    carton/cat/bird —— 零售类, 但线上是**安防场景** (人+车+路)
//
//	⇒ 白名单既"漏"又"冗", 且**无法**随场景演进 ——
//	  新增 IoT/零售品类时必须改代码 + 重编译 + 重部署.
//
// ★ 新的策略: 三层判定 (可配置, 覆盖硬编码兜底).
//
//	L1) InteractiveClasses (显式配置) —— 运维/业务可配, 最高优先级;
//	L2) InteractivePrefixes (显式配置) —— 支持前缀匹配, 覆盖品类变体
//	    (如 "handbag"/"handbag_large" 都命中 "handbag");
//	L3) 默认策略 (DefaultInteractivePolicy) —— 按**语义类别**判定,
//	    不依赖具体类名 ⇒ 新类别自动生效.
//
// ★ 为什么"语义类别"优于"枚举类名":
//
//	枚举是**开放语义**的错误建模 —— 类别是无穷的, 而类别**之间的
//	关系** (人会不会操作它) 是有限的. 按"人可操作物"这一**属性**分类,
//	新增一个类只需回答"它属于哪一类语义", 不必改代码.
//
// ★ 为什么保留 L1/L2 显式配置:
//
//	语义类别无法覆盖**业务特例** (如"货架在零售算交互, 在安防不算").
//	显式配置让业务方无需改代码即可调整.
type InteractivePolicy struct {
	// Classes 是显式列出的可交互类 (精确匹配, 归一化为小写).
	Classes []string
	// Prefixes 是显式列出的可交互类前缀 (前缀匹配).
	//
	// ★ 为什么要前缀: 类名常有变体 ("handbag" / "shopping_cart" / "cart_2"),
	//   精确枚举会漏. 前缀能覆盖一族.
	Prefixes []string
	// AllowExtraClasses 是否允许"额外的可交互类"参与.
	//
	// ★ 默认 false (保持与旧行为一致的保守策略):
	//   若为 true, 则所有**非固定设施**的类都算可交互 ⇒ 噪声大.
	AllowExtraClasses bool
	// DisableSemantic 关闭"语义类别"这一层判定.
	//
	// ★ 为什么需要 (而不是靠"配置空列表"来关闭):
	//   语义类别是**兜底默认**, 空列表**无法**关闭它 ——
	//   零值策略依然会按语义表判定.
	//   ⇒ 需要一个显式开关, 否则"只想用显式白名单"的运维诉求无法表达.
	//
	// ★ 关闭后的行为: 只有 Classes / Prefixes 里显式列出的类才算可交互.
	DisableSemantic bool
	// Taxonomy 是可外部扩展的语义分类体系 (2026-11-02).
	//
	// ★ 为什么需要它 (bug #semantic-taxonomy-not-extensible):
	//
	//	旧的五张硬编码表 (载具/容器/家具/设备/动物) 让"人可操作物"
	//	这一属性**完全由代码定义** ⇒ 新增品类必须改码 + 重编译 + 重部署.
	//	运维只有 AllowExtraClasses (整体宽松) / DisableSemantic (整体关闭)
	//	两个**全局**开关, 没有"扩展语义类别"的手段.
	//
	//	⇒ 这里把语义分类体系提升为**可配置的一等对象**:
	//	  - 运维可在 yaml 里定义新类目 (如"包装物": [pallet, crate_large]);
	//	  - 可按类目名灰度/关闭内置类目 (如关闭"动物");
	//	  - 可把某个类目标记为**排除类目** (固定设施).
	//
	//	★ 零值 (nil) ⇒ 回退到 DefaultTaxonomy(),
	//	  与旧行为**逐位一致** ⇒ 升级不改变既有结论.
	Taxonomy *SemanticTaxonomy
}

// DefaultInteractivePolicy 返回默认的语义类别策略.
//
// ★ 分类依据 (COCO 语义 + 通用视觉常识):
//
//	"人可操作物" (人拿/推/骑/坐/用的东西):
//	  - 载具: bicycle, motorcycle, scooter, cart, stroller, skateboard, ...
//	  - 容器: backpack, suitcase, handbag, box, package, basket, ...
//	  - 家具: chair, bench, table, desk, shelf, counter, ...
//	  - 设备: umbrella, laptop, phone, camera, ...
//	  - 动物: dog, cat, bird, horse (宠物互动)
//
//	"固定设施" (人只是**经过**, 不构成交互) —— 必须排除:
//	  - traffic light, stop sign, fire hydrant, parking meter, alarm
//	  - 建筑构件: door, window, sign
//
// ★ 为什么排除固定设施:
//
//	人站在红绿灯附近 ≠ 与红绿灯交互.
//	若纳入 ⇒ 每个路口场景都变成"人与红绿灯交互" ⇒ 纯噪声.
func DefaultInteractivePolicy() InteractivePolicy {
	return InteractivePolicy{
		Classes:  nil, // 走语义策略
		Prefixes: nil,
	}
}

// ★ 内置语义表已迁移到 taxonomy.go (DefaultTaxonomy).
//
//	原文件里的五张硬编码 map (interactiveVehicleClasses /
//	interactiveContainerClasses / interactiveFurnitureClasses /
//	interactiveDeviceClasses / interactiveAnimalClasses) 与
//	interactiveFixedFixtureClasses 均已删除, 理由:
//
//	1) 硬编码表无法被运维扩展 —— 新增品类必须改码 + 重编译 + 重部署;
//	2) 硬编码表与"排除表"分属两套机制, 语义不对称;
//	3) 迁移后语义体系是**有序类目列表**, 判定顺序显式, 天然可复算.
//
//	★ 行为兼容性: DefaultTaxonomy() 的类目与类名**逐项等价**于
//	  原五张表 + 原排除表 ⇒ 零配置部署的判定结果**逐位不变**.
//
//	★ 回归保障: 见 taxonomy_test.go 的 TestDefaultTaxonomyEquivalentToLegacyTables.
//
// IsInteractiveClass 判断某类别是否是"可交互物" (人可操作的对象).
//
// ★ 判定顺序 (优先级从高到低):
//  1. 固定设施排除表 ⇒ 永远不是 (最高优先级, 防止宽松模式误纳);
//  2. 显式 Classes ⇒ 是;
//  3. 显式 Prefixes 前缀匹配 ⇒ 是;
//  4. 语义类别表 (载具/容器/家具/设备/动物) ⇒ 是;
//  5. AllowExtraClasses=true 且不在排除表 ⇒ 是 (宽松模式);
//  6. 否则 ⇒ 不是.
//
// ★ 为什么"固定设施排除"优先级最高:
//
//	业务可能显式配 "traffic light" 想测试, 但那几乎一定是配置错误.
//	这里选择"排除表优先", 保证语义稳定.
func (p InteractivePolicy) IsInteractiveClass(class string) bool {
	c := strings.ToLower(strings.TrimSpace(class))
	if c == "" {
		return false
	}
	// 1) 固定设施排除 (最高优先级).
	//
	//	★ 走可扩展体系, 而不是硬编码的 interactiveFixedFixtureClasses:
	//	排除项也应可由运维扩展 (如"厂区配电柜"也算固定设施).
	if p.TaxonomyOf().IsFixedClass(c) {
		return false
	}
	// 2) 显式类.
	for _, x := range p.Classes {
		if strings.ToLower(strings.TrimSpace(x)) == c {
			return true
		}
	}
	// 3) 显式前缀.
	for _, pre := range p.Prefixes {
		pre = strings.ToLower(strings.TrimSpace(pre))
		if pre != "" && strings.HasPrefix(c, pre) {
			return true
		}
	}
	// 4) 语义类别表 (可被显式关闭, 可被外部扩展).
	//
	//	★ 走可扩展体系 (Taxonomy), 而不是硬编码的五张表:
	//	语义分类体系由配置驱动 ⇒ 新增/关闭类目无需改码.
	if !p.DisableSemantic {
		if p.TaxonomyOf().IsInteractiveClass(c) {
			return true
		}
	}
	// 5) 宽松模式.
	if p.AllowExtraClasses {
		return true
	}
	return false
}

// TaxonomyOf 取有效的语义体系 (nil ⇒ 默认内置体系).
//
// ★ 为什么单独抽出来:
//	零值 InteractivePolicy{} (测试里常见) 必须与 DefaultInteractivePolicy()
//	行为一致 ⇒ 语义体系必须在**每次判定时**解析, 不能只在构造时设置.
//
// ★ 为什么导出:
//	cmd/main.go 需要在启动日志里打印生效的类目数/类名数 (运维可观测).
func (p InteractivePolicy) TaxonomyOf() SemanticTaxonomy {
	if p.Taxonomy != nil {
		return *p.Taxonomy
	}
	return DefaultTaxonomy()
}

// interactiveClassSet 返回显式配置的类集合 (归一化, 供快速查表).
func (p InteractivePolicy) interactiveClassSet() map[string]bool {
	if len(p.Classes) == 0 {
		return nil
	}
	out := make(map[string]bool, len(p.Classes))
	for _, x := range p.Classes {
		x = strings.ToLower(strings.TrimSpace(x))
		if x != "" {
			out[x] = true
		}
	}
	return out
}

// maxInt64 / minInt64 是 int64 的取大/取小.
func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// segment 是轨迹被切分后的一个连续片段.
type segment struct {
	startTS   int64
	endTS     int64
	durationS int64
	frameIDs  []string
	// boxes 与 frameIDs 一一对应的逐帧包围盒 (2026-11-02).
	//
	// 可能比 frameIDs 短 (脏数据: 轨迹没有 FrameBoxes) ⇒ 上层需判空.
	boxes []TimedBox
}

// TimedBox 是带时间戳的归一化包围盒.
//
// ★ 为什么必须带时间戳 (2026-11-02):
//
//	"空间距离"只在**同一时刻**才有意义.
//	若把不同帧的框混在一起取 min, 会得到
//	"人在 t1 靠近车, 车在 t2 停在别处" ⇒ 距离 0 的假象.
//	⇒ 必须按时间对齐后再算距离.
type TimedBox struct {
	TS  int64
	Box track.Box
}

// splitTrack 按时间隙把一条轨迹切成若干连续片段.
//
// 切分是拓扑判断 (时间连续性), 必须确定性 ⇒ 用规则, 不用 LLM.
//
// 规则: 相邻两帧时间隙 > maxGapS ⇒ 在此断开 (一次离开, 一次新的进入).
//
// 边界: FrameIDs 与 FrameTimes 必须同长同序 (由 track.Associate 保证).
// 若长度不一致 (调用方手工构造的脏数据), 则保守返回**不切分**的单片段 ——
// 宁可少切, 不可错切 (错切会把两个不同的事件说成一个).
func splitTrack(tr track.Track, maxGapS int64) []segment {
	n := len(tr.FrameIDs)
	if n == 0 {
		return nil
	}
	if len(tr.FrameTimes) != n {
		// 脏数据: 无法逐帧判断 ⇒ 不切分.
		return []segment{{
			startTS:   tr.StartTS,
			endTS:     tr.EndTS,
			durationS: tr.EndTS - tr.StartTS,
			frameIDs:  append([]string(nil), tr.FrameIDs...),
		}}
	}

	var segs []segment
	curStart := 0
	for i := 1; i < n; i++ {
		gap := tr.FrameTimes[i] - tr.FrameTimes[i-1]
		if gap > maxGapS {
			// 在 i-1 与 i 之间断开.
			segs = append(segs, buildSegment(tr, curStart, i-1))
			curStart = i
		}
	}
	segs = append(segs, buildSegment(tr, curStart, n-1))
	return segs
}

// buildSegment 由轨迹的 [from, to] 帧区间构造片段.
func buildSegment(tr track.Track, from, to int) segment {
	ids := append([]string(nil), tr.FrameIDs[from:to+1]...)
	start := tr.FrameTimes[from]
	end := tr.FrameTimes[to]
	seg := segment{
		startTS:   start,
		endTS:     end,
		durationS: end - start,
		frameIDs:  ids,
	}
	// ★ 逐帧包围盒 (2026-11-02): 与 frameIDs 同区间切出.
	//	必须与 FrameTimes 同长同序 (三者由 Associate 保证对齐),
	//	否则无法把时间戳与框配对 ⇒ 不给 boxes (上层按"无空间信息"处理).
	if len(tr.FrameBoxes) == len(tr.FrameIDs) && len(tr.FrameTimes) == len(tr.FrameIDs) {
		seg.boxes = make([]TimedBox, 0, to-from+1)
		for i := from; i <= to; i++ {
			seg.boxes = append(seg.boxes, TimedBox{TS: tr.FrameTimes[i], Box: tr.FrameBoxes[i]})
		}
	}
	return seg
}

// deriveID 派生确定性 Episode ID.
//
// 为什么不用 uuid: 增量重跑必须幂等 —— 同一份数据重跑得到同一 ID,
// 才能走 INSERT OR REPLACE 而不产生重复行.
//
// 格式: "ep-{camera}-{class}-{startTS}" (与 track.MakeTrackID 同风格).
//
// ★ S11 (2026-10-28, bug #episode-id-collision) 修复记录:
//
//	修复前: 恒为 "ep-{camera}-{class}-{startTS}", **完全忽略 trackID 参数**.
//	        而 track.Associate 对同 camera+class+startTS 的多条轨迹
//	        (同帧多实例, 监控常态) 会派生出 "{cam}:{class}:{ts}#n" 的**序号**.
//
//	危害: Episode ID 丢失消歧信息 ⇒ 同帧多目标共用同一 ID;
//	      episodes.id 是 TEXT PRIMARY KEY 且写入用 INSERT OR REPLACE
//	      ⇒ 后写的行**静默覆盖**先写的行, 不报错、不告警.
//	      即: 一群人走过路口 ⇒ 只剩 1 个 Episode, 其余无声消失.
//
//	修复: 纳入 trackID 的消歧序号. 由于 trackID 形如
//	      "{cam}:{class}:{ts}" 或 "{cam}:{class}:{ts}#n",
//	      这里只取 "#n" 后缀作为 Episode 层的消歧位 ——
//	      无冲突时后缀为空 (ID 格式与修复前完全一致, 兼容既有数据),
//	      有冲突时追加 "-n".
//
//	为什么取后缀而不是整个 trackID: 整个 trackID 已含 camera/class/ts,
//	拼接会冗余且与既有 ID 格式不兼容, 破坏历史数据连续性.
func deriveID(cameraID, className string, startTS int64, trackID string) string {
	base := fmt.Sprintf("ep-%s-%s-%d", cameraID, className, startTS)

	// 从 trackID 提取消歧序号: "…#{n}" ⇒ n; 无后缀 ⇒ 无冲突.
	if i := strings.LastIndex(trackID, "#"); i >= 0 {
		if suffix := trackID[i+1:]; suffix != "" {
			return base + "-" + suffix
		}
	}
	return base
}

// ZhClassName 把英文类名映射为中文类名.
//
// 为什么本地实现而不用 rule.ZhClassNameByName:
//
//	episode 包不应依赖 rule 包 (rule 是 CEL 规则求值域).
//	但两处映射必须一致 ⇒ 下面这份表与 rule/cel_context.go 的
//	classZhByName **逐条对齐**, 注释里标注了对照关系.
//	若要改, 两处必须同步改 (已在 rule 包的注释里写明"避免两处映射漂移").
//
// 查不到时返回英文原样 (而不是空串): Episode 的 actor 必须能被检索,
// 空串会让 "class_zh_name IS NULL" 的查询漏掉它.
func ZhClassName(en string) string {
	if en == "" {
		return ""
	}
	// 已是中文 → 原样返回.
	if !isASCIIAlpha(en) {
		return en
	}
	if zh, ok := classZhByName[lowerTrim(en)]; ok {
		return zh
	}
	return en
}

// classZhByName COCO 英文类名 → 中文名 (与 rule/cel_context.go 对齐).
var classZhByName = map[string]string{
	"person":        "人",
	"bicycle":       "自行车",
	"car":           "汽车",
	"motorcycle":    "摩托车",
	"bus":           "公交车",
	"truck":         "卡车",
	"traffic light": "交通灯",
	"stop sign":     "停止标志",
	"cat":           "猫",
	"dog":           "狗",
	"backpack":      "背包",
	"suitcase":      "手提箱",
	"chair":         "椅子",
	"couch":         "沙发",
	"potted plant":  "盆栽",
	"bed":           "床",
	"dining table":  "餐桌",
	"toilet":        "马桶",
	"tv":            "电视",
	"laptop":        "笔记本电脑",
	"mouse":         "鼠标",
	"remote":        "遥控器",
	"cell phone":    "手机",
	"microwave":     "微波炉",
	"oven":          "烤箱",
	"toaster":       "烤面包机",
	"sink":          "水槽",
	"refrigerator":  "冰箱",
	"book":          "书",
	"clock":         "时钟",
	"vase":          "花瓶",
	"scissors":      "剪刀",
	"teddy bear":    "泰迪熊",
	"hair drier":    "吹风机",
	"toothbrush":    "牙刷",
}

// lowerTrim 转小写并去空白.
func lowerTrim(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// isASCIIAlpha 判断是否只含 ASCII 字母/空格/连字符/下划线.
func isASCIIAlpha(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == ' ' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
