/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    episode_client.go
 * @Brief     :    Hub → Worker 的 Episode 检索客户端 (知识层消费入口)
 * @History   :
 *    2026-10-30 Initial: 打通 "知识→对话" 断点 (bug #hub-never-queries-episodes)
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
)

// EpisodeQuery 是 Hub 向 Worker 查询 Episode 的请求参数.
//
// ★ 语义与 Worker 的 GET /api/v1/episodes/search 完全一致 ——
//
//	刻意复用同一套字段名, 避免在协议边界做无谓的翻译.
//
// ★ P0 FIX (2026-10-30, bug #episode-query-single-camera-only):
//
//	原契约里 camera_id 是**单数**, 且注释里写着
//	"Hub 必须适配, 不能想当然地传 camera_ids 数组 —— 那样 Worker 会静默忽略".
//
//	★ 这个"适配"本身就是缺陷的固化:
//
//	Worker 侧现在已支持 camera_ids (逗号分隔, 交集语义),
//	且旧接口 SearchEpisodes/ListEpisodes 内部已转为多摄像头实现.
//	所以 Hub 可以直接传**集合**, 不必再退化成"取第一个".
//
//	★ 为什么集合语义是正确的:
//
//	用户的自然查询是"**这些**摄像头里刚才发生了什么" —— 范围是集合.
//	单摄像头 API 迫使上层做 N 次查询再合并, 既慢又容易漏.
//
//	★ 兼容性: CameraID 仍保留 (向后兼容旧调用方),
//	两者会**合并去重**后一起下发.
type EpisodeQuery struct {
	// Q 是关键词 (空 ⇒ 不做文本过滤, 纯按时间窗/摄像头列出).
	Q string
	// Location 是**位置语义** (如 "东门"/"东门A区"), 按 episodes.zone 过滤.
	//
	// ★ 2026-11-03 (bug #episode-location-search-unreachable):
	//
	//	为什么需要独立字段 (而不是把地点混进 Q):
	//	  Q 走**全文索引** (FTS5 trigram), 匹配的是 Episode 的文本内容.
	//	  用户原始查询 ("东门A区发生过什么") 不是 Episode 的文本
	//	  ⇒ 全文匹配必然 0 命中.
	//	  实测 (生产): q="东门A区" ⇒ 5 条; q="东门A区发生过什么" ⇒ 0 条.
	//
	//	⇒ 地点必须走**结构化字段过滤** (zone 列), 与文本检索正交.
	//
	//	★ 兼容性: 为空时不下发 ⇒ Worker 行为完全不变 (零回归面).
	Location string
	// ZoneIDs 是**区域 ID 集合** (Hub 的 zones 表主键), 按 episodes.zone_id 精确过滤.
	//
	//	★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	★ 为什么需要它 (与 Location 的分工):
	//
	//	  Location (自由文本)  ⇒ Worker 侧 `zone LIKE '%东门%'`
	//	    ⇒ 前导通配符走不了 B-tree 索引
	//	    ⇒ 实测 126k 行全表扫描 >30s ⇒ Hub 侧 "context deadline exceeded"
	//	    ⇒ Episode 检索永远超时, episode_chunks 恒为 0.
	//
	//	  ZoneIDs (权威标识)   ⇒ Worker 侧 `zone_id IN (...)`
	//	    ⇒ 走 idx_episodes_zone_id ⇒ 毫秒级, 与表大小无关.
	//
	//	★ 为什么解析发生在 Hub:
	//	  zones 表在 Hub ⇒ 只有 Hub 能把"门口"这类口语词映射到确定的区域,
	//	  也只有 Hub 能区分不同园区的同名区域 ("A 园区东门" vs "B 园区东门").
	//
	//	★ 语义: 集合内是**并集** (OR).
	//	  Hub 的 SpatialResolver 已把层级展开为"该区域 + 所有子孙",
	//	  ⇒ 命中任一即为答案.
	//
	//	★ 兼容性: 为空时不下发 ⇒ Worker 行为完全不变 (零回归面).
	ZoneIDs []string
	// CameraID 限定摄像头 (空 ⇒ 不限).
	//
	// ★ 保留是为了兼容; 新代码请用 CameraIDs.
	CameraID string
	// CameraIDs 限定**多个**摄像头 (交集语义, 空 ⇒ 不限).
	//
	// ★ 与 CameraID 同时给出时, 两者合并去重.
	CameraIDs []string
	// TimeStart / TimeEnd 是秒级时间戳 (0 ⇒ 不限).
	TimeStart int64
	TimeEnd   int64
	// Limit 返回条数上限.
	Limit int
}

// EpisodeActor 是 Episode 中的参与者.
//
// ★ 必须与 Worker 的契约**逐字段**对齐 (contract-freeze-B):
//
//	Worker 端 episode_actors 的 JSON 形状是**对象数组**,
//	不是字符串数组 —— 若 Hub 声明成 []string, 反序列化会直接失败
//	(json: cannot unmarshal object into Go struct field ... of type string).
type EpisodeActor struct {
	EpisodeID   string  `json:"episode_id"`
	TrackID     int64   `json:"track_id"`
	ClassName   string  `json:"class_name"`
	ClassZhName string  `json:"class_zh_name"`
	Role        string  `json:"role"`
	FirstSeen   int64   `json:"first_seen"`
	LastSeen    int64   `json:"last_seen"`
	AppearCount int     `json:"appear_count"`
	Appearance  string  `json:"appearance,omitempty"`
	Confidence  float64 `json:"confidence"`
}

// EpisodeAction 是 Episode 中的一个动作.
//
// ★ 同样必须是对象: verb/subject/object 是闭合词表的核心字段,
//
//	丢掉它们 LLM 就只能说"有人动了一下"而说不出"进入/离开".
type EpisodeAction struct {
	EpisodeID  string  `json:"episode_id"`
	Seq        int     `json:"seq"`
	Verb       string  `json:"verb"`
	Subject    string  `json:"subject"`
	Object     string  `json:"object,omitempty"`
	Direction  string  `json:"direction,omitempty"`
	Count      int     `json:"count,omitempty"`
	Confidence float64 `json:"confidence"`
	AtOffsetMs int64   `json:"at_offset_ms"`
}

// Episode 是 Hub 侧的 Episode 视图.
//
// ★ 为什么不在 Hub 复制一份完整模型:
//
//	Episode 的字段定义属于 Worker 的知识层契约 (contract-freeze-B).
//	Hub 只需要其中"能被引用为证据"的子集 ——
//	id / title / summary / outcome / 时间范围 / 参与者.
//	复制全量模型会让契约在两侧漂移 (改一边忘另一边 ⇒ 静默不一致).
//
// ★ 字段名与 Worker 的 JSON 一致, 保证可以零翻译直传.
type Episode struct {
	ID         string `json:"id"`
	CameraID   string `json:"camera_id"`
	CameraName string `json:"camera_name,omitempty"`
	// Zone 是摄像头的位置语义 (如 "东门"/"收银台").
	//
	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//   Worker 侧 episodes.zone 列此前恒为空 (无摄像头元数据表 ⇒ 从不赋值).
	//   现由 Hub 在建流时下发 cameras.location, Worker 落库并回填到 Episode.
	//
	//   为什么 Hub 也要这个字段:
	//     RAG 的 Episode chunk 需要**位置语义**才能把用户查询里的地点词
	//     ("门口") 与事件关联起来 (否则 LLM 判定 "未被提及" 而拒答).
	//     之前只能靠 CameraName 反推, 而 CameraName 是显示名 ("东门A"),
	//     与 location ("东门") 粒度不同.
	Zone string `json:"zone,omitempty"`
	// ZoneID 是区域的**权威标识** (指向 Hub 的 zones 表).
	//
	//	★ 2026-11-04: Zone 是自由文本 (会分裂成 "东门"/"东门A区"),
	//	  ZoneID 才是可精确过滤、可去歧义的字段.
	ZoneID string `json:"zone_id,omitempty"`
	// SiteName 是所属站点名 (人类可读), 用于层级展示.
	SiteName string `json:"site_name,omitempty"`
	// ZonePath 是层级路径 ("园区A/1 号厂房/东门"), 用于语义层去歧义.
	ZonePath      string          `json:"zone_path,omitempty"`
	Title         string          `json:"title"`
	Summary       string          `json:"summary"`
	OutcomeType   string          `json:"outcome_type"`
	OutcomeLabel  string          `json:"outcome_label"`
	OutcomeSever  string          `json:"outcome_severity"`
	OutcomeResolv int             `json:"outcome_resolved"`
	StartedAt     int64           `json:"started_at"`
	EndedAt       int64           `json:"ended_at"`
	DurationMs    int64           `json:"duration_ms"`
	Actors        []EpisodeActor  `json:"actors,omitempty"`
	Actions       []EpisodeAction `json:"actions,omitempty"`
	EvidenceIDs   []string        `json:"evidence_ids,omitempty"`
	Tags          []string        `json:"tags,omitempty"`
}

// EpisodeSearchResponse 是 Worker 的响应.
type EpisodeSearchResponse struct {
	Episodes []Episode `json:"episodes"`
	Total    int       `json:"total"`
}

// EpisodeWindowStats 是 Worker 返回的时间窗聚合统计.
//
// ★ 2026-11-02 新增 (支撑"报表环比"能力):
//
//	按时间窗对 Episode 做 **精确聚合** (COUNT(*) GROUP BY).
//
// ★ 为什么不用 list + len() 统计:
//
//	Worker 的 list 端点 limit 上限是 500, 而生产 episodes 表已有
//	**91,856 行** (5 天量) ⇒ 用 list 再数长度会**严重低估**
//	(实测近 1 天就被截断在 500).
//
//	⇒ 环比统计必须用聚合端点, 否则"环比下降 80%"只是 limit 截断的假象.
//	⇒ 那是**统计谎报** —— 比没有对比更糟.
type EpisodeWindowStats struct {
	// Total 是窗口内 Episode 总数 (精确值, 不受 limit 截断).
	Total int `json:"total"`
	// ByOutcomeType 按 outcome_type 分组计数.
	ByOutcomeType map[string]int `json:"by_outcome_type"`
	// ByOutcomeLabel 按 outcome_label (真实中文标签) 分组计数.
	//
	// ★ 2026-11-02 新增: 直接取 Worker 侧的**真实**标签,
	//	避免上层硬编码 outcome_type→中文 映射带来的静默漂移.
	//
	//	生产实测取值: 短暂经过 / 长时间停留 / 发生交互 / 长时间徘徊 / (空)
	ByOutcomeLabel map[string]int `json:"by_outcome_label"`
	// OutcomeTypeLabels 是 outcome_type → 真实中文标签 的映射.
	//
	// ★ 2026-11-02 新增: 直接取 Worker 侧的**真实**标签,
	//	避免上层硬编码 outcome_type→中文 映射带来的静默漂移.
	//
	//	生产实测取值: pass_by→短暂经过, prolonged_stay→长时间停留,
	//	              interacted→发生交互, loitering→长时间徘徊
	OutcomeTypeLabels map[string]string `json:"outcome_type_labels"`
	// BySeverity 按 outcome_severity 分组计数.
	BySeverity map[string]int `json:"by_severity"`
	// ByCamera 按 camera_id 分组计数 (Top 20).
	ByCamera map[string]int `json:"by_camera"`
	// Unresolved 是尚未解决 (outcome_resolved=0) 的数量.
	Unresolved int `json:"unresolved"`
	// AvgDurationMs 是平均持续时长 (毫秒).
	AvgDurationMs int64 `json:"avg_duration_ms"`
}

// SearchEpisodes 查询 Worker 的 Episode 索引.
//
// ★ 这是 "知识→对话" 闭环的关键一环:
//
//	在修复前, Hub 的 Agent (search_events 等) 只检索 **detections** ——
//	即"帧级检测流水". 结果是:
//	  - 无法回答 "发生了什么 / 谁做了什么 / 结果如何"
//	  - 只能罗列时间点和检测框, 不能给叙事
//	  - grounding 的证据只能是 detection, 语义单薄
//
//	而 Episode 是**唯一**携带 title/summary/outcome/actions 的结构,
//	是"视频→知识"的语义桥梁. 没有它, 对话层只能是"搜索结果罗列".
//
// ★ 为什么用 GET + query 参数而不是 POST:
//
//	与 Worker 现有端点签名保持一致 (不改 Worker 协议), 减少协议面.
func (c *WorkerSearchClient) SearchEpisodes(ctx context.Context, q *EpisodeQuery) (*EpisodeSearchResponse, error) {
	if q == nil {
		q = &EpisodeQuery{}
	}
	params := url.Values{}
	if q.Q != "" {
		params.Set("q", q.Q)
	}
	// ★ 2026-11-03: 位置语义走独立参数 (Worker 按 episodes.zone 结构化过滤).
	//
	//   为什么不下发到 q: q 走全文索引, 整句自然语言必然 0 命中 (见 EpisodeQuery.Location 注释).
	if q.Location != "" {
		params.Set("location", q.Location)
	}
	// ★ 2026-11-04: 区域 ID 精确过滤 (走索引).
	//
	//   与 location 并存: location 是模糊兜底, zone_ids 是精确路径.
	if len(q.ZoneIDs) > 0 {
		params.Set("zone_ids", strings.Join(q.ZoneIDs, ","))
	}
	// ★ P0 FIX (2026-10-30, bug #episode-query-single-camera-only):
	//	摄像头集合: CameraID (单个) + CameraIDs (多个), 去重后一起下发.
	//
	//	★ Worker 现在支持 camera_ids (逗号分隔).
	//	  旧版 Worker 不认识这个参数 ⇒ 会忽略它 ⇒ 退化为"不限摄像头".
	//	  为避免这种静默降级, 这里**总是**至少下发 camera_id
	//	  (当集合只有 1 个时), 让旧版 Worker 也能正确过滤.
	cameras := make([]string, 0, len(q.CameraIDs)+1)
	seen := map[string]bool{}
	for _, cid := range q.CameraIDs {
		if cid == "" || seen[cid] {
			continue
		}
		seen[cid] = true
		cameras = append(cameras, cid)
	}
	if q.CameraID != "" && !seen[q.CameraID] {
		cameras = append(cameras, q.CameraID)
	}
	switch len(cameras) {
	case 0:
		// 不限摄像头.
	case 1:
		// ★ 单个时用 camera_id (旧版 Worker 也认).
		params.Set("camera_id", cameras[0])
	default:
		// 多个时用 camera_ids (逗号分隔).
		params.Set("camera_ids", strings.Join(cameras, ","))
		// ★ 同时下发 camera_id = 第一个 ⇒ 旧版 Worker 至少不会返回越权数据.
		//	  (旧 Worker 会忽略 camera_ids, 但 camera_id 会生效 ⇒ 范围偏窄而非偏宽)
		params.Set("camera_id", cameras[0])
	}
	if q.TimeStart > 0 {
		params.Set("time_start", strconv.FormatInt(q.TimeStart, 10))
	}
	if q.TimeEnd > 0 {
		params.Set("time_end", strconv.FormatInt(q.TimeEnd, 10))
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 10
	}
	params.Set("limit", strconv.Itoa(limit))

	endpoint := c.baseURL + "/api/v1/episodes/search"
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create episode search request: %w", err)
	}
	httpReq.Header.Set("X-Hub-Node-ID", c.nodeID)
	serviceauth.Apply(httpReq)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("episode search http call: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read episode search response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("episode search returned status %d: %s",
			resp.StatusCode, string(body))
	}

	var out EpisodeSearchResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode episode search response: %w (body=%s)",
			err, string(body[:min(200, len(body))]))
	}
	return &out, nil
}

// EpisodeStatsQuery 是时间窗聚合查询参数.
type EpisodeStatsQuery struct {
	// CameraIDs 限定摄像头集合 (空 ⇒ 不限).
	CameraIDs []string
	// TimeStart / TimeEnd 是秒级时间戳 (0 ⇒ 不限).
	TimeStart int64
	TimeEnd   int64
}

// EpisodeWindowStats 查询 Worker 的时间窗 Episode 聚合统计.
//
// ★ 与 SearchEpisodes 的区别:
//
//	SearchEpisodes 返回**明细列表** (limit 上限 500, 会截断).
//	EpisodeWindowStats 返回**精确聚合** (COUNT(*) GROUP BY, 不截断).
//
//	⇒ 凡是"统计/计数/对比"场景, 必须用本方法, 不可用 list 再数.
//
// ★ 端点: GET /api/v1/episodes/stats/window
//
//	(2026-11-02 新增于 Worker).
func (c *WorkerSearchClient) EpisodeWindowStats(ctx context.Context, q *EpisodeStatsQuery) (*EpisodeWindowStats, error) {
	if q == nil {
		q = &EpisodeStatsQuery{}
	}
	params := url.Values{}
	cameras := appendUniqueStrings(nil, q.CameraIDs...)
	switch len(cameras) {
	case 0:
		// 不限摄像头.
	case 1:
		// ★ 单个时用 camera_id (旧版 Worker 也认).
		params.Set("camera_id", cameras[0])
	default:
		params.Set("camera_ids", strings.Join(cameras, ","))
		// ★ 同时下发 camera_id = 第一个 ⇒ 旧版 Worker 至少不会返回越权数据.
		params.Set("camera_id", cameras[0])
	}
	if q.TimeStart > 0 {
		params.Set("time_start", strconv.FormatInt(q.TimeStart, 10))
	}
	if q.TimeEnd > 0 {
		params.Set("time_end", strconv.FormatInt(q.TimeEnd, 10))
	}

	endpoint := c.baseURL + "/api/v1/episodes/stats/window"
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create episode window stats request: %w", err)
	}
	httpReq.Header.Set("X-Hub-Node-ID", c.nodeID)
	serviceauth.Apply(httpReq)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("episode window stats http call: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read episode window stats response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("episode window stats returned status %d: %s",
			resp.StatusCode, string(body))
	}

	var out EpisodeWindowStats
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode episode window stats response: %w (body=%s)",
			err, string(body[:min(200, len(body))]))
	}
	return &out, nil
}

// appendUniqueStrings 合并去重 (跳过空串), 保序.
func appendUniqueStrings(dst []string, vals ...string) []string {
	seen := make(map[string]bool, len(dst)+len(vals))
	for _, v := range dst {
		if v != "" {
			seen[v] = true
		}
	}
	for _, v := range vals {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		dst = append(dst, v)
	}
	return dst
}
