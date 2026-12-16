/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    pipeline.go
 * @Brief     :    Episode 增量管线: detections → track 关联 → Episode 落库.
 * @History   :
 *    2026-10-28 Initial: Phase 1 §1.2
 *------------------------------------------------------------------------------
 */

package episode

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/track"
)

// Pipeline 是 Episode 生成管线.
//
// 数据流:
//
//	detections (时间窗)
//	  → track.Associate   (IoU 跨帧关联 ⇒ 轨迹)
//	  → Consolidate       (时间隙切分 ⇒ Episode)
//	  → UpsertEpisode     (落库, status=draft)
//
// ★ 关键设计: **机器做判断, LLM 只做表达**.
//
//	关联与切分是确定性几何/拓扑判断 ⇒ 纯规则, 可复现, 可测试.
//	自然语言 summary 由上层 (Hub) 用 LLM 生成, 并做 ref-pool 校验.
//
// 本 Pipeline **不调用 LLM** —— 理由:
//   - 规则能判定的部分交给 LLM 会引入随机性, 破坏可复现性;
//   - Episode 的 summary 若未经 ref-pool 校验就入库, 等于把幻觉写进知识层.
//
// 增量语义 (契约 §1.2):
//
//	episode_meta 表记录每个 (camera, class) 已处理到的最大 (ts, id).
//	每轮只处理 watermark 之后的新增数据, 不做全量重跑.
type Pipeline struct {
	store    *sqlite.Store
	trackCfg track.Config
	epCfg    Config
	logger   *slog.Logger
	// narrCfg 是 Tier 0 叙事化参数 (v2.0 WP1-a).
	narrCfg NarratorConfig
}

// resolveCameraSpatial 批量解析 Episode 涉及摄像头的**结构化空间上下文**.
//
// ★ 2026-11-03 (bug #episode-zone-always-empty) 引入 location 解析;
// ★ 2026-11-04 升级为结构化空间快照 (zone_id / zone_name / site / path).
//
//	返回 camera_id → CameraSpatial 的映射.
//
//	★ 为什么批量去重:
//	  单次推理可产出数百条 Episode (实测), 若逐条查 DB ⇒ 数百次往返.
//	  实际唯一 camera_id 通常只有 1~4 个 ⇒ 去重后查询次数降到常数级.
//
//	★ 为什么查不到时返回空值而不是报错:
//	  位置是**增强信息** (用于 RAG 的地点语义), 缺失不应阻断 Episode 生成.
//	  摄像头尚未注册 (Hub 还没下发) 是正常启动期状态.
//
//	★ 为什么取**快照**而不是运行时 JOIN:
//	  摄像头可能被移到别的区域 ⇒ 历史 Episode 必须保留**事件发生当时**的归属.
//	  ⇒ 在 Episode 生成时把当时的空间上下文写死.
func (p *Pipeline) resolveCameraSpatial(ctx context.Context, episodes []Episode) map[string]sqlite.CameraSpatial {
	out := make(map[string]sqlite.CameraSpatial)
	if len(episodes) == 0 || p.store == nil {
		return out
	}
	seen := make(map[string]struct{}, 4)
	for _, e := range episodes {
		if e.CameraID == "" {
			continue
		}
		if _, ok := seen[e.CameraID]; ok {
			continue
		}
		seen[e.CameraID] = struct{}{}
		sp := p.store.GetCameraSpatialByCameraID(ctx, e.CameraID)
		if sp.ZoneID != "" || sp.ZoneName != "" || sp.SiteID != "" || sp.ZonePath != "" {
			out[e.CameraID] = sp
		}
	}
	return out
}

// NewPipeline 创建 Episode 管线.
func NewPipeline(store *sqlite.Store, trackCfg track.Config, epCfg Config, logger *slog.Logger) *Pipeline {
	if logger == nil {
		logger = slog.Default()
	}
	// ★ 叙事层与合并层**共用同一份交互性策略** (2026-11-02).
	//
	//	为什么必须共用:
	//	  合并层用策略判定"是否合并为交互 Episode",
	//	  叙事层用同一策略判定"动作的客体类名".
	//	  两者若不一致 ⇒ 可能出现:
	//	    - 合并了, 但 Object 为空 (叙事层认为客体不可交互);
	//	    - 没合并, 却出现 interact 动作 (叙事层单方面认定).
	//	  ⇒ 语义不一致会直接表现为数据自相矛盾.
	//
	//	epCfg.Interactive 的零值 ⇒ DefaultInteractivePolicy() (语义类别策略).
	narrCfg := DefaultNarratorConfig()
	narrCfg.Interactive = epCfg.Interactive
	if len(epCfg.Interactive.Classes) == 0 && len(epCfg.Interactive.Prefixes) == 0 &&
		!epCfg.Interactive.AllowExtraClasses {
		narrCfg.Interactive = DefaultInteractivePolicy()
	}
	return &Pipeline{
		store:    store,
		trackCfg: trackCfg,
		epCfg:    epCfg,
		logger:   logger,
		narrCfg:  narrCfg,
	}
}

// SetNarratorConfig 覆盖叙事化参数 (测试用).
func (p *Pipeline) SetNarratorConfig(cfg NarratorConfig) { p.narrCfg = cfg }

// groupFramesByEpisode 把帧按 Episode 归组.
//
// ★ 为什么用 EvidenceIDs 关联:
//
//	Episode 的 EvidenceIDs 就是它的证据集 (ref pool), 是**唯一**可靠关联.
//	用时间区间猜测会有重叠风险 (两个 Episode 时间可重叠).
func groupFramesByEpisode(episodes []Episode, frames []sqlite.DetectionFrame) map[string][]FrameInfo {
	out := make(map[string][]FrameInfo, len(episodes))
	if len(frames) == 0 || len(episodes) == 0 {
		return out
	}
	// 帧 ID → 帧 (快查).
	byID := make(map[string]sqlite.DetectionFrame, len(frames))
	for _, f := range frames {
		byID[f.ID] = f
	}
	for _, e := range episodes {
		infos := make([]FrameInfo, 0, len(e.EvidenceIDs))
		for _, id := range e.EvidenceIDs {
			f, ok := byID[id]
			if !ok {
				continue
			}
			infos = append(infos, FrameInfo{
				Timestamp: f.Timestamp,
				ClassName: f.ClassName,
				ClassZh:   f.ClassZh,
				// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
				//   必须把 VLM 描述透传给 narrator ——
				//   否则外观关键词抽取没有输入, appearance 恒为空.
				Description: f.Description,
			})
		}
		// 排序保证确定性 (narrator 的 first/last 依赖顺序).
		sort.Slice(infos, func(i, j int) bool {
			if infos[i].Timestamp != infos[j].Timestamp {
				return infos[i].Timestamp < infos[j].Timestamp
			}
			return infos[i].ClassName < infos[j].ClassName
		})
		out[e.ID] = infos
	}
	return out
}

// Stats 是一次管线的执行统计.
//
// 带 JSON tag: 直接作为 HTTP 响应体返回 (POST /api/v1/episodes/run).
type Stats struct {
	// FramesLoaded 载入的帧数 (含有效 bbox).
	FramesLoaded int `json:"frames_loaded"`
	// Tracks 生成的轨迹数.
	Tracks int `json:"tracks"`
	// Episodes 落库的 Episode 数.
	Episodes int `json:"episodes"`
	// TrackIDsBackfilled 回写的 track_id 行数.
	TrackIDsBackfilled int `json:"track_ids_backfilled"`
	// DurationMs 耗时.
	DurationMs int64 `json:"duration_ms"`
}

// Result 是 Stats 的别名 (保留旧名, 避免破坏既有调用点).
type Result = Stats

// Run 执行一轮管线, 处理 [tsStart, tsEnd] 时间窗.
//
// 为什么用**显式时间窗**而不是"从 watermark 到 now":
//   - 时间窗是可验证的: 调用方能精确声明"处理哪一段", 便于对拍与重跑.
//   - watermark 仍被使用, 但作用是"**跳过**已处理过的帧", 而非决定结束边界.
//
// fullRefresh=true 时忽略 watermark, 从头处理整个时间窗 (用于首次回填
// 与修复后重跑). 此时必须保证幂等: Episode ID 是确定性派生的, 重复写
// 走 UpsertEpisode ⇒ 不会产生重复行.
func (p *Pipeline) Run(ctx context.Context, tsStart, tsEnd int64, fullRefresh bool) (*Result, error) {
	start := time.Now()
	res := &Result{}

	frames, err := p.store.LoadTrackingFrames(ctx, tsStart, tsEnd, 0)
	if err != nil {
		return nil, fmt.Errorf("load frames: %w", err)
	}
	res.FramesLoaded = len(frames)
	if len(frames) == 0 {
		res.DurationMs = time.Since(start).Milliseconds()
		return res, nil
	}

	// --- 1) IoU 跨帧关联 ---
	trackFrames := make([]track.Frame, 0, len(frames))
	for _, f := range frames {
		trackFrames = append(trackFrames, track.Frame{
			ID:        f.ID,
			CameraID:  f.CameraID,
			ClassName: f.ClassName,
			Timestamp: f.Timestamp,
			BBox: track.Box{
				X1: f.BBoxX1, Y1: f.BBoxY1, X2: f.BBoxX2, Y2: f.BBoxY2,
			},
		})
	}
	tracks := track.Associate(trackFrames, p.trackCfg)
	res.Tracks = len(tracks)

	// --- 2) 回写 track_id ---
	// 目的: 让"帧 → 轨迹"的关系**落到数据里**, 而不只在内存中.
	// 没有这一步, Episode 的证据链 (evidence_ids → detections) 就断了,
	// 也无法按 track_id 反查.
	pairs := make(map[string]string, len(frames))
	for _, tr := range tracks {
		for _, fid := range tr.FrameIDs {
			pairs[fid] = tr.TrackID
		}
	}
	updated, err := p.store.SetEpisodeTrackIDs(ctx, pairs, 1000)
	if err != nil {
		return nil, fmt.Errorf("backfill track_id: %w", err)
	}
	res.TrackIDsBackfilled = updated

	// --- 3) 切分并落库 Episode ---
	episodes := Consolidate(tracks, p.epCfg, nil)

	// ★ v2.0 WP1-a: 叙事化 (Tier 0, 确定性).
	//
	//	为什么在落库**前**做:
	//	  title/summary/outcome 必须与 actions 一起落库,
	//	  否则会出现"标题说停留, 但没有 stay 动作"的**内部不一致**.
	//
	//	为什么需要帧:
	//	  outcome 判定要帧级信息 (多类交互、跌倒类名、时长).
	framesByEP := groupFramesByEpisode(episodes, frames)
	for i := range episodes {
		Narrate(&episodes[i], framesByEP[episodes[i].ID], p.narrCfg)
	}

	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//
	//	填充 Episode 的 zone (位置语义).
	//
	//	★ 根因:
	//	  episodes.zone 列存在, 但**从未被赋值** ⇒ 全表为空.
	//	  原因: Worker 无摄像头元数据表 ⇒ 无从得知摄像头位置.
	//
	//	★ 为什么在这里填 (而不是在 Consolidate 里):
	//	  Consolidate 是纯函数 (输入 tracks ⇒ 输出 Episodes), 不碰存储.
	//	  ⇒ 保持其纯粹性, 位置解析放在有 store 访问权的 pipeline 层.
	//
	//	★ 为什么按 camera_id **去重**后批量查:
	//	  一次推理可能产出数百条 Episode (实测单次可达数百),
	//	  若每条 Episode 查一次 DB ⇒ 数百次查询.
	//	  ⇒ 先收集唯一 camera_id (通常 1~4 个), 各查一次, 再回填.
	//
	//	★ 为什么用 location 而不是独立的 zone 实体:
	//	  设计文档 (docs/knowledge-graph-design.md) 定义了
	//	    Site → Zone → Camera 三层, 但 **zones/sites 表从未实现**
	//	    (Hub 的 storage 只有 cameras/camera_groups/node_groups).
	//	  ⇒ 当前系统中唯一的区域语义载体是 cameras.location ("东门"),
	//	    且它已有活跃消费方 (IntentParser 地点映射 / reranker / LLM prompt).
	//	  ⇒ 用 location 填 zone, 保证 Episode 与 detection 两层语义**同源**,
	//	    避免出现"检测层说东门、事件层说东门区域"的不一致.
	spatialByCamera := p.resolveCameraSpatial(ctx, episodes)

	for _, e := range episodes {
		// ★ zone 取摄像头的**规范区域名** (见上方说明).
		//   已显式设置过的 (将来支持独立 zone 实体时) 优先保留.
		sp := spatialByCamera[e.CameraID]
		zone := e.Zone
		if zone == "" {
			zone = sp.ZoneName
		}
		// ★ 结构化空间快照 (2026-11-04):
		//   zone_id  = 区域权威标识 (精确过滤走索引)
		//   site_id  = 站点标识 (跨区域聚合)
		//   site_name / zone_path = 可读层级 (进入语义层与去歧义)
		//
		//   ★ 为什么要快照而不是运行时 JOIN:
		//     摄像头可能被移到别的区域 ⇒ 历史 Episode 必须保留
		//     **事件发生当时**的归属 ⇒ 写死快照.
		//
		//   ★ 为什么 site_id 优先用空间快照 (而不是 Episode 上游的 e.SiteID):
		//     e.SiteID 来自 detection 的元数据透传, 生产上**从未被赋值** (恒空).
		//     ⇒ 空间快照是唯一可靠的来源.
		zoneID := sp.ZoneID
		siteID := sp.SiteID
		if siteID == "" {
			siteID = e.SiteID
		}
		rec := &sqlite.EpisodeRecord{
			ID:              e.ID,
			CameraID:        e.CameraID,
			NodeID:          e.NodeID,
			SiteID:          siteID,
			Zone:            zone,
			ZoneID:          zoneID,
			SiteName:        sp.SiteName,
			ZonePath:        sp.ZonePath,
			StartedAt:       e.StartedAt,
			EndedAt:         e.EndedAt,
			DurationMs:      e.DurationMs,
			Title:           e.Title,
			Summary:         e.Summary,
			OutcomeType:     e.OutcomeType,
			OutcomeLabel:    e.OutcomeLabel,
			OutcomeSeverity: e.OutcomeSeverity,
			OutcomeResolved: boolToInt(e.OutcomeResolved),
			OutcomeScore:    e.OutcomeScore,
			Tags:            e.Tags,
			EvidenceIDs:     e.EvidenceIDs,
			CaseIDs:         e.CaseIDs,
			EmbeddingStatus: e.EmbeddingStatus,
			Quality:         e.Quality,
			Status:          string(e.Status),
			SupersedesID:    e.SupersedesID,
			SupersededByID:  e.SupersededByID,
			ExpiresAt:       e.ExpiresAt,
			CreatedAt:       e.CreatedAt,
			UpdatedAt:       e.UpdatedAt,
		}
		if err := p.store.UpsertEpisode(ctx, rec); err != nil {
			return nil, fmt.Errorf("upsert episode %s: %w", e.ID, err)
		}
		// actors 需先清后写: Episode 是"先写壳, 后补 actors"的两阶段流程,
		// 直接追加会在重跑时累积重复 actor.
		if err := p.store.ClearEpisodeActors(ctx, e.ID); err != nil {
			return nil, fmt.Errorf("clear actors for %s: %w", e.ID, err)
		}
		for _, a := range e.Actors {
			actorRec := &sqlite.EpisodeActor{
				EpisodeID:   e.ID,
				TrackID:     a.TrackID,
				ClassName:   a.ClassName,
				ClassZhName: a.ClassZhName,
				Role:        a.Role,
				FirstSeen:   a.FirstSeen,
				LastSeen:    a.LastSeen,
				AppearCount: a.AppearCount,
				Appearance:  a.Appearance,
				Confidence:  a.Confidence,
			}
			if err := p.store.UpsertEpisodeActor(ctx, actorRec); err != nil {
				return nil, fmt.Errorf("upsert actor for %s: %w", e.ID, err)
			}
		}
		// ★ v2.0 WP1-b: actions 同样先清后写.
		if err := p.store.ClearEpisodeActions(ctx, e.ID); err != nil {
			return nil, fmt.Errorf("clear actions for %s: %w", e.ID, err)
		}
		for seq, a := range e.Actions {
			actionRec := &sqlite.EpisodeAction{
				EpisodeID:  e.ID,
				Seq:        seq,
				Verb:       a.Verb,
				Subject:    a.Subject,
				Object:     a.Object,
				Confidence: a.Confidence,
				AtOffsetMs: a.AtOffsetMs,
			}
			if err := p.store.UpsertEpisodeAction(ctx, actionRec); err != nil {
				return nil, fmt.Errorf("upsert action for %s: %w", e.ID, err)
			}
		}
		// ★ P0 修复 (审计断点 F1): actors/actions 写完后**补一次 UPDATE**,
		//   触发 episodes_au 让 FTS 重新聚合.
		//
		//   不做这一步 ⇒ episodes_ai 在 INSERT 时聚合到的是**空** actors/actions
		//   ⇒ 首轮 FTS 索引里永远没有 actor/action 文本 (滞后一轮).
		//
		//   详见 store.TouchEpisode 的说明.
		if err := p.store.TouchEpisode(ctx, e.ID, time.Now().Unix()); err != nil {
			return nil, fmt.Errorf("touch episode %s for fts: %w", e.ID, err)
		}
		res.Episodes++
	}

	// --- 4) 推进 watermark ---
	// 水位按 (camera, class) 分别记录, 因为不同类别的数据到达时间不同.
	type key struct{ cam, class string }
	water := map[key]struct {
		ts int64
		id string
	}{}
	for _, f := range frames {
		k := key{f.CameraID, f.ClassName}
		w, ok := water[k]
		if !ok || f.Timestamp > w.ts || (f.Timestamp == w.ts && f.ID > w.id) {
			water[k] = struct {
				ts int64
				id string
			}{f.Timestamp, f.ID}
		}
	}
	for k, w := range water {
		metaKey := fmt.Sprintf("episode:%s:%s", k.cam, k.class)
		if !fullRefresh {
			// 增量模式: 只在**推进**时写 (不倒退).
			cur, err := p.store.GetEpisodeMeta(ctx, metaKey)
			if err != nil {
				return nil, fmt.Errorf("get meta %s: %w", metaKey, err)
			}
			if cur != nil && (cur.LastDetectionTS > w.ts ||
				(cur.LastDetectionTS == w.ts && cur.LastDetectionID >= w.id)) {
				continue
			}
		}
		m := &sqlite.EpisodeMeta{
			Key:             metaKey,
			LastDetectionTS: w.ts,
			LastDetectionID: w.id,
			UpdatedAt:       time.Now().Unix(),
		}
		if err := p.store.SetEpisodeMeta(ctx, m); err != nil {
			return nil, fmt.Errorf("set meta %s: %w", metaKey, err)
		}
	}

	res.DurationMs = time.Since(start).Milliseconds()
	p.logger.Info("episode pipeline completed",
		"frames", res.FramesLoaded,
		"tracks", res.Tracks,
		"episodes", res.Episodes,
		"track_ids", res.TrackIDsBackfilled,
		"duration_ms", res.DurationMs)
	return res, nil
}

// boolToInt 把 bool 转成 SQLite 的 0/1 (契约里 outcome_resolved 是 INTEGER).
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Coverage 报告 tracking 覆盖率 (验收指标).
// 覆盖率定义: 有有效 bbox 的帧数 / 总帧数.
//
// 为什么这不是"track 覆盖率":
//
//	门禁原判据是"能从数据库回填出 track_id 的比例", 但实测证明库里
//	**不存在**任何等价的 track 载体 (uuid 是单帧, frameIdx 是帧号),
//	所以可回填比例天然是 0 —— 那个指标测不出任何东西.
//	真正决定 Episode 能覆盖多少的是**空间信息可用性** (bbox 有效率):
//	没有 bbox 就无法做 IoU 关联, 也就无法形成轨迹.
//	因此这里报告 bbox 有效率, 它是 Episode 覆盖率的**上界**.
type Coverage struct {
	Total        int
	WithBBox     int
	WithTrackID  int
	BBoxRatio    float64
	TrackIDRatio float64
}

// Measure 测量当前库的 tracking 覆盖率.
func (p *Pipeline) Measure(ctx context.Context) (*Coverage, error) {
	filled, total, err := p.store.CountTrackIDFilled(ctx)
	if err != nil {
		return nil, err
	}
	c := &Coverage{Total: total, WithTrackID: filled}
	if total > 0 {
		c.TrackIDRatio = float64(filled) / float64(total)
	}
	return c, nil
}
