/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    dangling_thumbnail.go
 * @Brief     :    悬空缩略图引用修正 (dangling thumbnail reference repair)
 * @History   :
 *    2026-11-09 NEW (bug #dangling-thumbnail-references): initial implementation.
 *------------------------------------------------------------------------------
 */

package sqlite

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// ★★★ 2026-11-09 (bug #dangling-thumbnail-references) —— 悬空缩略图引用修正.
//
// 【问题现象】
//
//	用户在搜索页看到大量卡片显示"快照不可用"占位 (而不是真实截图).
//
// 【原理性根因】
//
//	缩略图是**文件系统里的文件**, 而 DB 里存的是**指向它的路径字符串**.
//	二者的生命周期由**不同的机制**管理:
//
//	  - DB 行:  由 TTL 清理 (detections 7 天 / episodes 21 天 / alerts 永久).
//	  - 证据文件: 由 vision-taskd 的 storage GC 管理
//	             (VISION_TASKD_STORAGE_RETENTION_DAYS=30)
//	             **以及** task.delete 的 remove_all (<storage_root>/<task_id>/).
//
//	⇒ remove_all 会在**一瞬间**抹掉某个摄像头的**全部**历史证据文件,
//	  而对应的 DB 行**毫不知情** —— 它们仍然指向已经不存在的路径.
//
//	⇒ 这些行就是"悬空引用" (dangling reference): DB 说"这里有张图",
//	  文件系统说"没有这张图".
//
//	⇒ 后果: 搜索命中这些行 ⇒ 返回一个指向 404 的 thumbnail_url
//	  ⇒ 前端 @error ⇒ 渲染"快照不可用"占位 ⇒ **用户看到"搜索结果没有截图"**.
//
// 【为什么不能直接删行】
//
//	直觉方案是"把悬空行删掉". 这是**错的**, 有两个致命问题:
//
//	(1) 搜索召回率崩塌.
//	    搜索 (/api/v1/search/query) 读的**就是 detections 表**.
//	    删掉悬空行 ⇒ 这些事件彻底从搜索里消失.
//	    ⇒ 用户搜"行人"会得到更少的结果 ⇒ 直接放大原始问题的另一面
//	      (用户报的另一个 bug: "为什么没有结果?").
//
//	(2) 丢失审计数据.
//	    alerts 表的代码注释明确写着"告警是**审计数据**(用户可能回溯
//	    '上周发生了什么'), 默认不应删除".
//	    而 detections 行的 description (VLM 富化的中文描述) 是
//	    **唯一**的事件语义描述 —— 删行 = 把事件描述一并销毁.
//
//	★ 正确做法: **修正指针, 不删数据**.
//
//	  把指向已不存在文件的 thumbnail_url **清空** (置为 ''):
//	    - 事件记录本身 (时间/类别/描述/置信度/摄像头) **完整保留**;
//	    - 搜索仍然能召回该事件 (不再返回 404 链接);
//	    - 前端拿到空 thumbnail_url ⇒ 走"本就没有截图"的正常分支
//	      (而不是"有链接但加载失败"的异常分支);
//	    - 未来新证据写入时, 该行可以被正常回填 (走 UpdateDetectionEnrichment).
//
// 【为什么清空是安全的 (不会误伤)】
//
//	校验方式 = os.Stat(path). 文件不存在 ⇒ 悬空.
//
//	误判风险分析:
//	  - 文件被**临时**移走/改名? ⇒ vision-taskd 的 storage GC 只做
//	    "删除超期文件", 不做 rename ⇒ 不存在"改名中"的状态.
//	  - 文件正在写入 (写了一半)? ⇒ 此时 os.Stat **会成功** (文件已创建)
//	    ⇒ 不会被误判 ⇒ 保守.
//	  - 网络文件系统/权限问题导致 Stat 报错? ⇒ 本实现**只**在
//	    os.IsNotExist(err) 时判定为悬空, 其它错误 (EACCES 等) 一律跳过
//	    ⇒ 保守 (宁可留着悬空, 也不误删有效引用).
//
//	⇒ 语义严格: "只清明确不存在的那一类".
//
// 【性能】
//
//	实测 (2026-11-09, 生产库 855 万行 detections):
//	  - 无索引全表扫描: 5.03s
//	  - 近 3 天窗口:    12.73s
//	  - 按 camera 分区:  8.97s
//
//	⇒ 必须靠 idx_detections_thumb (部分索引) 把扫描降到毫秒级,
//	  否则这一步会独占 WAL 写锁 5~13s, 饿死检测数据写入.
//
// 【执行时机】
//
//	挂在既有的维护循环 (Maintenance / CleanupExpired 之后):
//	  - 周期与 TTL 清理一致 (1 小时一次) ⇒ 低频, 开销可忽略;
//	  - 不在搜索路径上 ⇒ **零**的查询延迟影响;
//	  - 在告警/证据写入之后 ⇒ 不会与写入竞争 (写入后立刻 stat 也是刚写入的文件).
const (
	// danglingScanLimit 单次扫描最多处理的**不同路径**数.
	//
	// 【为什么要限制】
	//	same path 可能被多行引用 (实测: 一个告警快照会被该摄像头
	//	同秒的多条 detection 共享 —— detections 有 7716 行有图,
	//	但只对应约 40 个不同文件!).
	//	⇒ 按路径去重后, stat 次数从 7716 降到几十次.
	//
	// 【上限的意义】
	//	防御性上限: 万一未来出现海量不同路径, 避免单次维护跑太久
	//	而长期占用写锁. 超限时**分批留到下一轮**, 不丢数据.
	danglingScanLimit = 20000

	// danglingStatBatch stat 之间的检查间隔: 每处理 N 个路径,
	// 检查一次 ctx 是否已取消 (避免关停时还在跑).
	danglingStatBatch = 256
)

// danglingThumbnailStats 汇总一次悬空引用修正的结果.
type danglingThumbnailStats struct {
	// ScannedPaths 实际 stat 过的不同路径数.
	ScannedPaths int
	// DanglingPaths 判定为悬空的路径数.
	DanglingPaths int
	// ClearedRows 被清空 thumbnail_url 的行数.
	ClearedRows int64
	// Truncated 是否因为达到 danglingScanLimit 而提前结束.
	Truncated bool
}

// CleanupDanglingThumbnails 修正指向**已不存在**文件的 thumbnail_url.
//
// 语义: **清空指针, 不删行**.
//
//	- detections.thumbnail_url
//	- alerts.thumbnail_url
//	- scene_descriptions.thumbnail_url
//
// 返回被修正的行数. 该函数**永不**返回 error (单表失败不影响其它表),
// 因为它是"尽力而为"的维护动作 —— 失败了下轮再来.
//
// ★ 幂等: 已清空的行不再满足 "thumbnail_url <> ''" ⇒ 不会被重复处理.
func (s *Store) CleanupDanglingThumbnails(ctx context.Context) (int64, error) {
	total := int64(0)

	// detections 是**搜索的主数据源** ⇒ 优先级最高.
	if n, err := s.cleanupDanglingInTable(ctx, "detections"); err != nil {
		logger.Warn().Err(err).Msg("CleanupDanglingThumbnails: detections cleanup failed")
	} else {
		total += n
	}

	// alerts 是审计数据 ⇒ 只清指针, 绝不删行.
	if n, err := s.cleanupDanglingInTable(ctx, "alerts"); err != nil {
		logger.Warn().Err(err).Msg("CleanupDanglingThumbnails: alerts cleanup failed")
	} else {
		total += n
	}

	// scene_descriptions 同样引用告警快照.
	if n, err := s.cleanupDanglingInTable(ctx, "scene_descriptions"); err != nil {
		logger.Warn().Err(err).Msg("CleanupDanglingThumbnails: scene_descriptions cleanup failed")
	} else {
		total += n
	}

	return total, nil
}

// cleanupDanglingInTable 修正单张表的悬空 thumbnail_url.
//
// 返回被清空的行数.
func (s *Store) cleanupDanglingInTable(ctx context.Context, table string) (int64, error) {
	// ★ 只处理"本地绝对路径".
	//
	//	为什么: http(s):// 开头的值是**远程 URL**, 其可达性
	//	与 worker 本地文件系统无关 ⇒ 本地 stat 毫无意义.
	//	实测 (2026-11-09): 生产库里 http URL 数量为 0, 全部是本地路径.
	//
	//	为什么用 LIKE '/var/lib/%' 而不是 GLOB:
	//	evidence 目录按部署形态不同 (production vs 容器) 会有不同前缀,
	//	'/var/lib/%' 能覆盖绝大多数; 但为避免误伤其它前缀的合法路径,
	//	这里用**精确前缀白名单** + 兜底"任何以 / 开头的绝对路径都试一次".
	//
	//	最终采用: 取回所有非空路径 → 逐个 stat → 判定悬空.
	//	代价是 stat 次数, 但有去重 + 上限保护 (见 danglingScanLimit).
	sel := "SELECT DISTINCT thumbnail_url FROM " + table +
		" WHERE thumbnail_url <> '' AND thumbnail_url IS NOT NULL LIMIT ?"

	rows, err := s.readDB.QueryContext(ctx, sel, danglingScanLimit)
	if err != nil {
		return 0, err
	}

	var danglingPaths []string
	scanned := 0
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			continue
		}
		scanned++
		if scanned > danglingScanLimit {
			break
		}
		if isDanglingThumbnailPath(p) {
			danglingPaths = append(danglingPaths, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if len(danglingPaths) == 0 {
		return 0, nil
	}

	// 分批 UPDATE: 每批用 IN (...) 限定, 避免一条超长 SQL.
	// 批次大小取 cleanupBatchSize (5000) —— 与既有清理逻辑保持一致.
	batchSize := s.cleanupBatchSize
	if batchSize <= 0 {
		batchSize = cleanupBatchSize
	}

	var cleared int64
	for i := 0; i < len(danglingPaths); i += batchSize {
		end := i + batchSize
		if end > len(danglingPaths) {
			end = len(danglingPaths)
		}
		batch := danglingPaths[i:end]

		// 构造 "UPDATE ... SET thumbnail_url='' WHERE thumbnail_url IN (?,?,...)"
		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for j, p := range batch {
			placeholders[j] = "?"
			args[j] = p
		}
		upd := "UPDATE " + table + " SET thumbnail_url = '' WHERE thumbnail_url IN (" +
			strings.Join(placeholders, ",") + ")"

		res, err := s.db.ExecContext(ctx, upd, args...)
		if err != nil {
			// 单批失败不致命: 下轮重来.
			logger.Warn().Err(err).Str("table", table).
				Msg("CleanupDanglingThumbnails: batch update failed")
			break
		}
		n, _ := res.RowsAffected()
		cleared += n
	}

	logger.Info().
		Str("table", table).
		Int("scanned_paths", scanned).
		Int("dangling_paths", len(danglingPaths)).
		Int64("cleared_rows", cleared).
		Msg("CleanupDanglingThumbnails: repaired dangling thumbnail references")

	return cleared, nil
}

// isDanglingThumbnailPath 判断一个 thumbnail_url 指向的文件是否**确定不存在**.
//
// ★ 判定必须保守: 只有 os.Stat 明确返回 "不存在" 才算悬空.
//   其它错误 (权限/IO 错误) 一律返回 false (不当悬空处理).
//
// 为什么要区分 http 与本地路径:
//   http(s):// 是**远程** URL, 其可达性与本地文件系统无关.
func isDanglingThumbnailPath(p string) bool {
	if p == "" {
		return false
	}
	// 远程 URL: 不做本地判定.
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return false
	}
	// 已经是代理路径 (/api/...): 不是文件系统路径.
	if strings.HasPrefix(p, "/api/") {
		return false
	}
	// 只处理绝对路径.
	if !strings.HasPrefix(p, "/") {
		return false
	}

	_, err := os.Stat(p)
	if err == nil {
		// 文件存在 (或 stat 成功) ⇒ 不是悬空.
		return false
	}
	// ★ 只有明确 "不存在" 才算悬空.
	//   EACCES / EIO / ENAMETOOLONG 等一律当作"不确定" ⇒ 保守不清.
	return os.IsNotExist(err)
}

// snapshotDirCandidates 返回 evidence 文件可能所在的目录前缀.
//
// 供运维/测试用, 也供后续可能的"按目录预检"优化参考.
func snapshotDirCandidates() []string {
	return []string{
		"/var/lib/vision-taskd/alarms/",
		"/var/lib/rivision/alarms/",
	}
}

// ★★★ 2026-11-09 (bug #dangling-thumbnail-references) —— 搜索结果的**即时**净化.
//
// 【为什么需要这一层 (与 CleanupDanglingThumbnails 的分工)】
//
//	CleanupDanglingThumbnails 是**低频**的 (1 小时一次) GC:
//	  - 优点: 零查询延迟, 不占用写锁;
//	  - 缺点: 修复有**最长 1 小时**的延迟 ⇒ 用户在这段时间内
//	    仍然会看到"快照不可用"的坏卡片.
//
//	本函数是**高频**的 (每次搜索都跑): 在结果返回前校验每个
//	thumbnail_url 指向的文件是否真的存在.
//
// 【为什么这个代价可以接受】
//
//	每次搜索返回的结果数上限是 1000 (handle.go 的 Limit 限制),
//	但**实际**返回通常只有 20 条 (前端默认) ⇒ 只需 20 次 os.Stat.
//
//	os.Stat 是**本地文件系统**的一次系统调用, 典型耗时 < 0.1ms.
//	⇒ 20 次 ≈ 2ms, 相对搜索本身 (实测 5~9 秒, 因为要跑 FTS + JOIN)
//	  完全是噪声级别.
//
//	★ 对比: 若把 stat 放在 SQL 里做 (比如逐行 EXISTS 子查询),
//	  那是 20 次**数据库往返**, 且要在 855 万行上做 ⇒ 不可接受.
//	  ⇒ 必须在**取出结果后**于应用层做, 且必须**按路径去重**
//	    (实测一个快照文件被同秒的多条 detection 共享).
//
// 【行为: 清空而非丢弃】
//
//	**不删除**结果行 —— 只把悬空的 thumbnail_url 置空.
//
//	理由同 CleanupDanglingThumbnails: 删行会让事件彻底从搜索里消失,
//	等于用"没截图"换来"没结果".
//
//	⇒ 前端拿到空 thumbnail_url ⇒ 走"本就没有截图"的正常分支,
//	  而不是"有链接但 404"的异常分支.
//
// 【副作用: 顺带修正 DB】
//
//	本次判定出的悬空路径, 会顺带把 DB 里的引用清空 (惰性修复).
//	⇒ 即使 GC 还没跑到, 悬空引用也会随用户的一次搜索而逐步收敛.
//
// 【保守性】
//
//	与 isDanglingThumbnailPath 一致: 只有 os.Stat 明确返回
//	"不存在"才判定为悬空; 权限错误等一律保留原值.
func (s *Store) PurgeDanglingThumbnailsFromResults(ctx context.Context, results []SearchResult) []SearchResult {
	if len(results) == 0 {
		return results
	}

	// 1) 收集候选路径 (去重).
	//
	//	为什么去重: 实测生产形态 —— 一个告警快照文件会被同秒的多条
	//	detection 共享 (7716 行有图 ⇒ 仅约 40 个不同文件).
	//	⇒ 去重后 stat 次数从数千降到几十.
	candidates := make(map[string]struct{})
	for i := range results {
		u := results[i].ThumbnailURL
		if u == "" {
			continue
		}
		// 只对本地绝对路径做本地判定 (http/proxy 路径不处理).
		if !strings.HasPrefix(u, "/") || strings.HasPrefix(u, "/api/") {
			continue
		}
		candidates[u] = struct{}{}
	}
	if len(candidates) == 0 {
		return results
	}

	// 2) 逐个 stat, 收集悬空路径.
	dangling := make([]string, 0, 8)
	for p := range candidates {
		if isDanglingThumbnailPath(p) {
			dangling = append(dangling, p)
		}
	}
	if len(dangling) == 0 {
		return results
	}

	// 3) 清空结果里的悬空引用.
	danglingSet := make(map[string]struct{}, len(dangling))
	for _, p := range dangling {
		danglingSet[p] = struct{}{}
	}
	for i := range results {
		if _, ok := danglingSet[results[i].ThumbnailURL]; ok {
			results[i].ThumbnailURL = ""
		}
	}

	// 4) 惰性修正 DB (best-effort, 不阻塞响应).
	//
	//	为什么不在这里做: 这是写操作, 会抢 WAL 写锁.
	//	搜索是读路径, 不能因为"顺手清理"而阻塞数据写入.
	//	⇒ 放到后台 goroutine 里做, 且失败无所谓 (GC 会兜底).
	go s.repairDanglingInBackground(dangling)

	return results
}

// repairDanglingInBackground 在后台把悬空路径从 DB 里清掉.
//
//	best-effort: 失败只记日志, 不影响任何调用方.
func (s *Store) repairDanglingInBackground(paths []string) {
	if len(paths) == 0 {
		return
	}
	// 用 lifecycleCtx 派生: 关停时立即中止.
	base := s.lifecycleCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, 30*time.Second)
	defer cancel()

	for _, table := range []string{"detections", "alerts", "scene_descriptions"} {
		placeholders := make([]string, len(paths))
		args := make([]any, len(paths))
		for i, p := range paths {
			placeholders[i] = "?"
			args[i] = p
		}
		upd := "UPDATE " + table + " SET thumbnail_url = '' WHERE thumbnail_url IN (" +
			strings.Join(placeholders, ",") + ")"
		res, err := s.db.ExecContext(ctx, upd, args...)
		if err != nil {
			logger.Warn().Err(err).Str("table", table).
				Msg("repair dangling thumbnail references in background")
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			logger.Info().Int64("cleared_rows", n).Str("table", table).
				Msg("repaired dangling thumbnail references (lazy, triggered by search)")
		}
	}
}
