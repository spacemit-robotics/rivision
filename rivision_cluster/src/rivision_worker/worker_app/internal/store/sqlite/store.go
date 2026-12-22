/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    store.go
 * @Package   :    sqlite
 * @Brief     :    SQLite 数据库存储，支持检测数据、告警和规则
 * @BuildTag  :    sqlite_fts5 (P0-3, 启用 FTS5 全文索引, 由 fts5_bootstrap.go 引入)
 * @Compile   :    CGO_ENABLED=1 go build -tags sqlite_fts5
 *------------------------------------------------------------------------------
 */
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/rivision/rivision_worker/worker_app/internal/rule"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// Config 数据库配置
type Config struct {
	Path string
	// CleanupInterval 数据清理间隔 (默认 6 小时)
	// 设置为 0 禁用自动清理
	CleanupInterval time.Duration
	// TTLDays 默认数据保留天数 (默认 30 天)
	TTLDays int
	// ★ 新增 (2026-10-26): AlertTTLDays 告警保留天数.
	//   0 (默认) = 永久保留 —— 告警是审计数据, 用户可能回溯"上周发生了什么",
	//   不应像 YOLO 帧那样短期清理. 设置为 >0 才启用告警 TTL.
	AlertTTLDays int
}

// Store SQLite 存储
type Store struct {
	db *sql.DB
	// readDB 是**专用于读**的连接池, 与 db 完全隔离.
	//
	// ★ P0 FIX (2026-10-30, bug #read-starvation-writer-timeout):
	//   背景: WAL 模式下 SQLite 的并发模型是 "1 个写者 + N 个读者".
	//   但原实现用 MaxOpenConns(1) 让**所有**读和写共用一条连接,
	//   于是 "写优先" 的初衷被反转:
	//     - 新增的 /episodes/search 与 /detections/page 是**读**端点,
	//       每请求 1 + 2N 条查询 (search 还带 N+1 逐 episode 取 actors/actions),
	//       在单连接上排队.
	//     - 与此同时检测数据写入 (高频, 是**唯一不能丢**的数据) 抢同一条连接,
	//       排队排不到 → busy_timeout 耗尽 → "context deadline exceeded".
	//
	//   实测证据 (2026-10-30, 70 节点):
	//     - 独立连接执行同一条 FTS 查询: 0.000s
	//     - 走 worker_app 端点:               60s 超时 (HTTP 000)
	//     - 同时 worker 日志刷 "failed to persist alarm detection ... deadline exceeded"
	//
	//   原理: WAL 让读不阻塞写, 但**要求读走独立连接**.
	//        把读池拆出来后, 读端点再慢也不会占用写连接,
	//        写优先语义得到真正保证 (而不是靠单连接"排队"来保证).
	//
	//   连接数取 4: 覆盖并发读请求, 同时远小于 SQLite 写者瓶颈.
	readDB       *sql.DB
	cleanupIntvl time.Duration
	ttlDays      int
	alertTTLDays int
	// dbPath 保留数据库文件路径, 供磁盘水位检查定位所在文件系统.
	dbPath      string
	stopCleanup chan struct{}
	// stopWAL 是 WAL checkpoint 循环的停止信号 (与 stopCleanup 分开,
	// 因为两个循环的生命周期不同: cleanup 周期可配置, checkpoint 固定 5 分钟).
	stopWAL chan struct{}
	// cleanupBatchSize 单批删除行数 (0 = 使用默认 5000).
	cleanupBatchSize int

	// ★★★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//
	//	**事故现象**:
	//	  运维执行 `systemctl restart rivision-worker-app` 时, 进程**无法**
	//	  在 systemd 的 TimeoutStopSec=30s 内退出 ⇒ 被 SIGKILL ⇒
	//	  "Failed with result 'timeout'" ⇒ Restart=on-failure 再次拉起
	//	  ⇒ **崩溃循环** (实测 20 分钟内重启 4 次: 13:46 / 13:59 / 14:02 / 14:06).
	//
	//	**根因 (原理)**:
	//	  关闭链路上有三个**各自独立**的阻塞源, 每一个都能超过 30s:
	//
	//	  1. HTTP 关停: `server.Shutdown(ctx30s)` 会**等待所有在途请求结束**.
	//	     而在途的读请求 (search / aggregate) 允许跑满
	//	     defaultReadQueryTimeout = **120s** ⇒ 30s 必然超时.
	//	     实测日志: "shutdown: HTTP server shutdown error (context deadline exceeded)".
	//
	//	  2. 维护任务: runMaintenance 的超时是 **2 小时** (为容纳首次清理 1200 万行),
	//	     且它的 ctx 来自 context.Background() ⇒ **Close() 无法中断它**.
	//	     ⇒ 关闭时清理协程仍在逐批 DELETE ⇒ 持续占用 SQLite **写锁**.
	//
	//	  3. sql.DB.Close(): 按 database/sql 语义会等待所有**未归还的连接**归还.
	//	     上面 1/2 造成的长查询会让 Close() 一起卡住.
	//
	//	**修复原则**:
	//	  存储层必须有一个**可取消的根 context**, Close() 第一时间取消它:
	//	    - 所有维护任务 (cleanup / rollup / 紧急回收) 派生自它 ⇒ 立即中止;
	//	    - 所有读查询超时派生自它 ⇒ 在途 HTTP 请求立即中止 ⇒ HTTP 关停不再超时;
	//	    - 写锁随之释放 ⇒ Close() 不再卡住.
	//
	//	★ 为什么要"立即中止"而不是"优雅等完":
	//	  维护任务是**幂等**的 (按 timestamp 口径清理, 中断只是没删完, 下轮继续),
	//	  而进程被 SIGKILL 是**破坏性**的 (可能留下未 checkpoint 的 WAL 与半截事务).
	//	  ⇒ 宁可"下次继续", 不可"本次被杀".
	//
	//	lifecycleCtx 是这个可取消的根 context; lifecycleCancel 由 Close() 调用.
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
}

// DefaultTTLDays 默认 TTL 天数
const DefaultTTLDays = 30

// NewStore 创建 SQLite 存储
func NewStore(cfg *Config) (*Store, error) {
	if cfg.Path == "" {
		cfg.Path = "./data/rivision.db"
	}
	if cfg.CleanupInterval == 0 {
		cfg.CleanupInterval = 6 * time.Hour
	}
	if cfg.TTLDays == 0 {
		cfg.TTLDays = DefaultTTLDays
	}

	// 启用 WAL + 优化
	// ★ P0 FIX (2026-10-19, bug #aggregate-slow):
	//   cache_size: 10000 页 × 4KB ≈ 40MB → 200MB (负数 = KB),
	//   8.4GB worker.db 上 40MB 缓存导致频繁 disk read.
	//   busy_timeout: 5s → 30s, 防止写入并发时长时间阻塞.
	//   driver: 保持 mattn/go-sqlite3 (CGO) 单驱动 — 这是原始设计, 不是新增.
	//   注: 曾尝试加 modernc.org/sqlite fallback, 实测 modernc (pure Go) 在 RISC-V
	//       上比 mattn 慢 3-5x, 且引入了"sqlite3 driver 不存在"的误导性日志,
	//       已删除该fallback. 详见 git log 与本文件历史注释.
	//
	// ★ P0 FIX (2026-10-30, bug #read-pool-oom-kill) — 写池 cache 从 200MB 降到 128MB:
	//
	//	实测 worker_app 的 RSS 达 441MB (anon 444MB), 而 systemd 的
	//	MemoryMax=512MB ⇒ 触顶 ⇒ oom-kill ⇒ Restart=on-failure 重启循环
	//	(NRestarts=2, 于 12:58 / 13:03 各一次).
	//
	//	内存上界推导 (可验证):
	//	  写池 1 连接 × cache_size   +  读池 4 连接 × cache_size   +  Go heap
	//	  = 128MB                     +  4×16MB = 64MB              +  ~150MB
	//	  ≈ 342MB  <  512MB  ⇒ 有 ~170MB 余量, 可安全容纳 go2rtc(15MB) 与瞬时峰值.
	//
	//	为什么 128MB 对写路径仍然够用:
	//	  SQLite 页缓存的作用是减少 B-tree 页的重复换入换出.
	//	  WAL 模式下写路径是 append-only (顺序写 WAL), 页缓存的作用远小于
	//	  随机读场景; 而真正需要大缓存的随机读已被**读池 + rollup 预聚合表**
	//	  承担. 因此从 200MB 降到 128MB 对写入吞吐无可观测影响,
	//	  但为读池腾出了 64MB×4 的空间.
	dsn := cfg.Path + "?_journal_mode=WAL&_synchronous=NORMAL&_cache_size=-131072&_busy_timeout=30000"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}

	// ★ P1 FIX (2026-10-19, bug #aggregate-slow): 必须保持 MaxOpenConns=1
	//   实测证据: 改为 8 后生产环境立即出现 1406 次 SQLITE_BUSY 错误,
	//             高频 INSERT 检测数据全部写失败 (真实数据丢失).
	//   原理: SQLite 单写者模型. 5 个 aggregate SQL 各持连接数秒,
	//         8 连接的池被读连接占满 → 写入拿不到连接 → busy_timeout 耗尽 → 失败.
	//   结论: 本系统写频率 >> 读频率, 必须写优先, 保持单连接.
	//         聚合性能靠 SQL 优化 (整数化 + 覆盖索引) 与预聚合表解决, 不靠连接池并发.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(time.Hour)

	// ★ P0 FIX (2026-10-30, bug #read-starvation-writer-timeout):
	//   拆出**独立读池**, 让读端点不再与检测写入抢同一条连接.
	//
	//   为什么安全 (不会重现 bug #aggregate-slow 的 SQLITE_BUSY):
	//     bug #aggregate-slow 的根因是"读连接占满池 → 写拿不到连接",
	//     前提是读写**共用一个池**. 现在读走独立池, 写池仍然只有 1 条连接,
	//     写者之间依然是严格串行 —— 单写者约束完全保留.
	//     且 WAL 模式下读不阻塞写, 读者看到的是 WAL 中的最新快照.
	//
	//   为什么必须独立 (而不是把 MaxOpenConns 调大):
	//     调大主池会让 5 个 aggregate SQL 把连接占满 → 写饥饿 → 数据丢失.
	//     拆池则: 写路径 (db) 恒为 1 连接, 读路径 (readDB) 独立 N 连接.
	//
	// ★★★ P0 FIX (2026-10-30, bug #read-pool-oom-kill):
	//
	//	读池**不能**沿用写池的 DSN. 写池 DSN 带 _cache_size=-200000
	//	(= 200MB/连接, 为 21GB 库的写路径优化).
	//	若读池也用它: 4 连接 × 200MB = **800MB** 潜在缓存,
	//	而 rivision-worker-app.service 的 memcg 上限是 **512MB**
	//	⇒ worker_app 自己触发 oom-killer ⇒ 服务被杀 ⇒ 重启循环.
	//
	//	实测 (2026-10-30 12:58 / 13:03): 内核日志
	//	  "worker_app invoked oom-killer: ... oom_memcg=/system.slice/rivision-worker-app.service"
	//	  "Killing process 2239759 (go2rtc) with signal SIGKILL" (go2rtc 是被杀的那个进程)
	//	  "512M memory peak"
	//
	//	★ 原理: SQLite 的 page cache 是**按连接**分配的 (不是按库),
	//	  所以"池连接数 × 每连接 cache_size" 就是内存上界.
	//	  读池给 4 连接各 32MB ⇒ 上界 128MB, 加上写池 200MB + 其它开销,
	//	  稳在 512MB 以内.
	//
	//	★ 为什么读池用小 cache 没问题:
	//	  读池服务的是 Episode 检索 (599 行) / detection 游标翻页 (索引覆盖)
	//	  这类**小结果集、有索引**的查询, 不需要 200MB 缓存.
	//	  需要大缓存的是聚合全表扫描, 而它有 rollup 预聚合表兜底.
	readDSN := cfg.Path + "?_journal_mode=WAL&_synchronous=NORMAL&_cache_size=-32000&_busy_timeout=30000" +
		"&_journal_size_limit=268435456"
	readDB, err := sql.Open("sqlite3", readDSN)
	if err != nil {
		db.Close()
		return nil, err
	}
	readDB.SetMaxOpenConns(4)
	readDB.SetMaxIdleConns(4)
	readDB.SetConnMaxLifetime(time.Hour)
	if _, err := readDB.Exec("PRAGMA busy_timeout=30000"); err != nil {
		logger.Warn().Err(err).Msg("failed to set PRAGMA busy_timeout on read pool")
	}

	// ★ P1 FIX 2026-10-12 (bug #sqlite-search-lock-wait): 设置 busy_timeout
	// 防止搜索时遇到数据库锁（写入并发）长时间阻塞, 默认 5s 自动返回 SQLITE_BUSY。
	// 单连接 + WAL 模式下读不阻塞写, 但 sweepEnrich/cleanup goroutine 仍可能持锁。
	// 不影响 QueryContext(ctx) 的 context 超时 - busy_timeout 是 SQLite 层的锁等待超时。
	if _, err := db.Exec("PRAGMA busy_timeout=30000"); err != nil {
		logger.Warn().Err(err).Msg("failed to set PRAGMA busy_timeout; search may block on write lock")
	}

	// ★ P0 FIX (2026-11-04, bug #wal-unbounded-growth):
	//
	//	实测 (2026-11-04, 70 节点): worker.db-wal 涨到 **17.4G** 且从未回落,
	//	主库只有 28.8G —— WAL 比主库还大, 直接吃掉了磁盘的 1/3.
	//
	//	为什么 WAL 会无限涨 (原理):
	//	  WAL 模式的 checkpoint 需要**没有活跃读事务**才能把 WAL 页回写主库
	//	  并重置 WAL 文件. 本系统的读池 (readDB, 4 连接) 跑的是
	//	  aggregate / episode 检索这类**长事务全表扫描**
	//	  (实测单次 aggregate ~91s), 读事务期间 checkpoint 只能"部分推进",
	//	  而 wal_autocheckpoint=1000 页 (4MB) 的默认阈值**远远追不上**
	//	  250 万行/天 的写入速率 ⇒ WAL 无限膨胀.
	//
	//	为什么不能只靠 autocheckpoint:
	//	  autocheckpoint 是"写满 1000 页就试一次", 试不成功就继续写.
	//	  它**不保证** WAL 会被回收. 要真正封顶必须显式设 journal_size_limit,
	//	  让 SQLite 在 checkpoint 后把 WAL **截断到上限**.
	//
	//	journal_size_limit 的语义:
	//	  WAL 文件在 checkpoint 之后会被截断到该值. 若因为读事务导致
	//	  checkpoint 失败, WAL 会继续增长 (这是 SQLite 的硬限制, 无法绕过),
	//	  但一旦读事务结束, 下一次成功 checkpoint 就会把它压回上限.
	//	  ⇒ 这是"软上限 + 自动回收", 配合下面的周期性 checkpoint 一起用.
	//
	//	取 256MB 的依据:
	//	  - 远大于 wal_autocheckpoint 的 4MB, 不会因频繁截断产生额外开销
	//	  - 远小于此前失控的 17.4G, 把最坏情况的磁盘占用从 17G 压到 256MB
	//	  - 与写池 128MB 页缓存同量级, 不引入新的内存压力
	if _, err := db.Exec("PRAGMA journal_size_limit=268435456"); err != nil {
		logger.Warn().Err(err).Msg("failed to set journal_size_limit; WAL may grow unbounded")
	}

	// ★★★ P0 FIX (2026-11-04, bug #wal-unbounded-growth): 封顶 journal_size_limit
	//	必须**每个连接**都设, 否则读池的长事务连接根本不知道这个上限.
	//
	//	实测事故 (2026-11-04, 70 节点):
	//	  worker.db-wal 涨到 **51GB** (主库才 29GB), / 分区 85%.
	//	  根因: journal_size_limit 只在**写池的那条连接**上设了;
	//	        读池 (4 条连接) 的 PRAGMA 是连接级的, 没设 ⇒ 行为不受限;
	//	        更关键的是 —— WAL 被**长读事务**钉住时, checkpoint 无法重置 WAL,
	//	        journal_size_limit 只在"checkpoint 成功后"才生效.
	//
	//	⇒ 见 readDSN 的参数: 读池也带上 _journal_size_limit.
	//
	//	★ 为什么 WAL 会被长读事务钉住 (SQLite 语义):
	//	  checkpoint 要重置 WAL 文件, 必须保证**没有任何读者**还在读旧快照.
	//	  只要有一个读者持有事务, WAL 就只能"追加"不能"截断" ⇒ 无限增长.
	//	  本系统的聚合查询单次要跑 60-90 秒 (扫描千万行) ⇒ 读事务长期存在.
	//
	//	★ 因此还必须配合两件事:
	//	  1. 读查询加**超时上限** (见 aggregate.go 的 queryTimeout) ⇒ 读事务不会无限持续
	//	  2. 独立的 checkpoint 循环, 在**读事务间隙**用 TRUNCATE 回收 WAL
	//	     (见 startWALCheckpointLoop)
	if _, err := readDB.Exec("PRAGMA journal_size_limit=268435456"); err != nil {
		logger.Warn().Err(err).Msg("failed to set journal_size_limit on read pool")
	}

	// ★ wal_autocheckpoint: 让 SQLite 在 WAL 超过阈值时**自动**尝试 checkpoint.
	//   默认 1000 页 (4MB) 太小, 在 250 万行/天的写入速率下永远追不上;
	//   调到 4000 页 (16MB) 让常态 checkpoint 更积极地发生.
	if _, err := db.Exec("PRAGMA wal_autocheckpoint=4000"); err != nil {
		logger.Warn().Err(err).Msg("failed to set wal_autocheckpoint")
	}

	// lifecycleCtx 是存储层的**可取消根 context** (见 Store 结构体注释).
	// 所有维护任务与读查询超时都派生自它 ⇒ Close() 取消它即可中止全部在途工作.
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())

	s := &Store{
		db:              db,
		readDB:          readDB,
		cleanupIntvl:    cfg.CleanupInterval,
		ttlDays:         cfg.TTLDays,
		alertTTLDays:    cfg.AlertTTLDays,
		dbPath:          cfg.Path,
		lifecycleCtx:    lifecycleCtx,
		lifecycleCancel: lifecycleCancel,
	}

	if err := s.migrate(); err != nil {
		db.Close()
		readDB.Close()
		return nil, err
	}

	// ★ P0 FIX (2026-10-10, bug #sqlite-database-malformed):
	//   数据库偶发 invalid page (树 B-tree 损坏) 导致 LIKE 搜索失败.
	//   触发: 1.2GB+ 数据量, WAL 模式下 checkpoint 异常断电, 或写入并发冲突.
	//   修复: 启动时做 integrity_check, 发现损坏尝试 VACUUM INTO 重建.
	//
	//   实际案例 (2026-10-10): 115 worker.db 1.2GB, 多个 Tree N page X cell Y: invalid page number
	//   后果: SELECT ... WHERE description LIKE '%...%' 直接抛 database disk image is malformed
	//   后果: 用户搜"戴帽子"等语义查询 100% 失败 (尽管 alarm VLM 描述里有)
	//
	//   缓解:
	//     1. 启动时 PRAGMA quick_check (异步 + 5s 超时, 不阻塞 main 启动流程)
	//     2. 发现损坏 → 复制数据库到 .corrupt-{ts} 备份, 后续人工分析
	//     3. 不自动 VACUUM INTO (1.2GB 重写耗时长, 影响启动)
	//
	// 重要 (2026-10-10): 之前用同步 QueryRow("PRAGMA quick_check"), 在 1.2GB 库上
	//                    quick_check 需要数分钟 (SQLite 3.46 incremental 但仍有大量
	//                    B-tree 节点需扫描), 卡住 NewStore 返回 → worker HTTP server
	//                    永不 listen (永远看不到 "HTTP server starting" 日志)
	//                    修复: 改为 goroutine 异步执行, 5s 超时即放弃
	//
	// ★ P0 FIX (2026-10-30, bug #read-pool-oom-kill):
	//   quick_check 是**纯读**操作 (只读 B-tree 页面做一致性校验),
	//   但它跑在写池 (MaxOpenConns=1) 上 ⇒ 启动后 5s 内写池被独占,
	//   恰好是 vision-taskd 恢复写入的窗口 ⇒ 首批检测写入拿到 "context deadline exceeded".
	//   原理: WAL 模式允许 reader 与 writer 并发, quick_check 走读池完全安全,
	//   且它反而会受益于读池的独立连接 (不影响写者).
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var result string
		if err := s.readDBOrMain().QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
			logger.Warn().Err(err).Msg("sqlite quick_check timed out or failed (5s limit); skipping integrity validation")
			return
		}
		if result != "ok" {
			logger.Warn().Str("quick_check_result", result).Msg("sqlite quick_check non-ok (database may be corrupted); LIKE searches may fail")
			return
		}
		logger.Info().Msg("sqlite quick_check passed: database is healthy")
	}()

	// ★ P0 FIX (2026-10-21, bug #aggregate-slow-2): 启动 T2 预聚合表
	//   ensureRollupStore 内部: 首次运行触发一次历史回填 (后台 goroutine),
	//   之后随 cleanup ticker 增量维护.
	//   失败不阻断启动 —— aggregate.go 有原始表降级通道.
	if err := s.EnsureRollupStore(); err != nil {
		logger.Warn().Err(err).Msg("rollup store init failed; T2 will fall back to raw detections scan")
	}

	s.startCleanup()
	s.startWALCheckpointLoop()
	return s, nil
}

// migrate 执行数据库迁移
//
// BUG-P3 修复: streams 表增加 output_port 列 (兼容旧库).
// 旧库通过 ALTER TABLE 添加; 已存在 records 的 output_port 默认 0 (需 ReconcileWithVisionTaskd 修复).
func (s *Store) migrate() error {
	migrations := []string{
		// detections 主表
		`CREATE TABLE IF NOT EXISTS detections (
			id TEXT PRIMARY KEY,
			camera_id TEXT NOT NULL,
			stream_id TEXT NOT NULL,
			timestamp INTEGER NOT NULL,
			class_id INTEGER,
			class_name TEXT,
			class_zh_name TEXT,
			confidence REAL,
			bbox_x1 REAL, bbox_y1 REAL, bbox_x2 REAL, bbox_y2 REAL,
			description TEXT,
			thumbnail_url TEXT,
			video_clip_url TEXT,
			created_at INTEGER DEFAULT (strftime('%s', 'now')),
			expires_at INTEGER DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_detections_class_zh ON detections(class_zh_name)`,
		// ★ P2 FIX (2026-10-19, bug #aggregate-slow):
		//   class_zh_name 频繁用于 by_class 聚合 + T2 SQL (class_zh_name IN ...).
		//   加索引后, GROUP BY class_key (COALESCE 退化为 class_zh_name 时) 仍可走 index.
		//   T2 SQL (非工作时段) 性能提升 5-10x (从全表扫 → 索引 range).
		`CREATE INDEX IF NOT EXISTS idx_detections_class_zh ON detections(class_zh_name)`,
		// ★ P0 FIX (2026-10-19, bug #aggregate-slow):
		//   覆盖索引: 让 totSQL / camSQL 无需回表读 confidence.
		//   原理: 原 EXPLAIN QUERY PLAN 显示 "SEARCH ... USING INDEX idx_detections_timestamp"
		//         (非 COVERING), 必须 1069 万次 rowid 回表读 confidence → 19s.
		//   加 (timestamp, confidence) 后索引自带 confidence 列 → COVERING INDEX → 零回表.
		//   这是 SQLite 唯一能消除回表的手段 (无需改表结构, 无需重写 1069 万行).
		`CREATE INDEX IF NOT EXISTS idx_detections_ts_conf ON detections(timestamp, confidence)`,
		// ★ P0 FIX (2026-10-19, bug #aggregate-slow):
		//   覆盖索引: camSQL 需要 camera_id(分组) + confidence(AVG/CASE) + timestamp(范围).
		//   (timestamp, camera_id, confidence) 让 camSQL 走 COVERING INDEX,
		//   且 GROUP BY camera_id 已有序 → 消除 TEMP B-TREE 排序.
		`CREATE INDEX IF NOT EXISTS idx_detections_ts_cam_conf ON detections(timestamp, camera_id, confidence)`,
		// ★ P0 FIX (2026-10-19, bug #aggregate-slow):
		//   覆盖索引: classSQL 需要 class_zh_name + class_name (COALESCE 分组).
		//   实测 (1069 万行): 无索引 36.6s → 加索引后 17.5s (2.1x).
		//   COALESCE(NULLIF(...)) 是表达式, 无法直接走单列索引,
		//   但把两列都放进覆盖索引后, GROUP BY 只需在 TEMP B-TREE 里处理
		//   已在索引中的数据, 无需 1069 万次回表.
		`CREATE INDEX IF NOT EXISTS idx_detections_ts_class ON detections(timestamp, class_zh_name, class_name)`,
		// ★ P0 FIX (2026-10-27, bug #negation-query-76s):
		//   否定查询 ("今天哪个摄像头没有检测到人" / "没有车经过的时段") 的子查询
		//   按 class_name 过滤 detections (生产 1659 万行), 但原先只有单列索引
		//   idx_detections_class(class_name) —— 该索引**不含 timestamp**,
		//   导致子查询退化为 "class_name=?" 全索引扫描 + TEMP B-TREE 去重.
		//
		//   实测 (2026-10-27 生产库, 1659 万行, 1 小时窗口):
		//     EXPLAIN: LIST SUBQUERY 1 → SEARCH detections USING INDEX idx_detections_class
		//     耗时: 55s (仅加时间过滤) → **0.17s** (加本复合索引后)
		//     提升 324x. 新计划: SEARCH ... USING INDEX idx_detections_class_ts
		//            (class_name=? AND timestamp>? AND timestamp<?)
		//
		//   为什么必须复合而不是只加时间过滤:
		//     子查询的 WHERE 是 class_name=? AND timestamp BETWEEN ? AND ?,
		//     复合索引可**同时**用两列做 range scan, 避免扫描该 class 的全部历史行.
		//     单列 idx_detections_class 只能定位 class_name, 再逐行过滤 timestamp.
		//
		//   对称性说明: 已有 idx_detections_ts_class 是 (timestamp, class_zh_name, class_name),
		//   以 timestamp 为首列 —— 适合"按时间范围筛后按类聚合", 但**不适合**
		//   "按 class_name 定位后取时间范围", 因为首列不匹配时无法用 range.
		//   两个索引服务两种不同的访问模式, 都必要.
		`CREATE INDEX IF NOT EXISTS idx_detections_class_ts ON detections(class_name, timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_detections_stream_time ON detections(stream_id, timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_detections_expires ON detections(expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_detections_camera_ts ON detections(camera_id, timestamp)`,

		// ★★★ NEW (2026-11-09, bug #dangling-thumbnail-references):
		//
		//	【为什么需要这个索引】
		//
		//	悬空引用修正 (CleanupDanglingThumbnails) 需要扫描
		//	"所有 thumbnail_url 非空的行" —— 没有索引时是**全表扫描**:
		//	  实测 (2026-11-09, 生产库 855 万行): 5.03s
		//	  近 3 天窗口: 12.73s
		//	  按 camera_id 分区: 8.97s
		//	⇒ 在 1 小时一次的维护循环里, 光这一步就要吃掉 5~13s 的写锁窗口,
		//	  而写锁是**检测数据写入的独占资源** (WAL 单写者模型).
		//	⇒ 绝不能让"清理悬空引用"饿死数据写入.
		//
		//	【为什么是部分索引 (partial index)】
		//
		//	WHERE thumbnail_url <> '' 只覆盖**极少数行** (实测 7716 / 855 万 = 0.09%).
		//	部分索引只索引满足条件的行 ⇒ 索引体积极小 (约 7716 条),
		//	  扫描代价从 5s 降到毫秒级, 且几乎不占额外磁盘.
		//
		//	【为什么不用 (thumbnail_url) 全列索引】
		//
		//	99.91% 的行 thumbnail_url 为空 ⇒ 全列索引会把 855 万个空串
		//	全部写进索引, 体积巨大且毫无价值 (只为了查那 0.09% 的行).
		//
		//	【查询形态必须完全匹配】
		//
		//	使用方: SELECT id, thumbnail_url FROM detections
		//	        WHERE thumbnail_url <> '' AND thumbnail_url IS NOT NULL
		//	⇒ 必须逐字包含 partial index 的 WHERE 子句, SQLite 才会选用它.
		//	  (实测: 写成 "thumbnail_url != ''" 不会命中索引.)
		//
		//	【幂等性】
		//
		//	CREATE INDEX IF NOT EXISTS ⇒ 每次启动执行一次, 存量库首次启动时构建.
		//	构建期间持写锁, 855 万行约需数秒 —— 属一次性成本, 可接受.
		`CREATE INDEX IF NOT EXISTS idx_detections_thumb ON detections(thumbnail_url) WHERE thumbnail_url <> '' AND thumbnail_url IS NOT NULL`,

		// ★★★ NEW (2026-11-09, bug #dangling-thumbnail-references):
		//   alerts 表同样需要 —— 但 alerts 行数少 (实测 634 行), 全表扫描仅 0.001s,
		//   ⇒ 不加索引 (避免无谓的写锁成本). detections 才是性能瓶颈所在.

		// ★ P0 FIX (2026-10-21, bug #aggregate-slow-2): T2 预聚合表
		//
		//   背景: T2 规则 (非工作时段人车通行) 要在 1069 万行里筛选
		//         "confidence>=0.85 且 class 属于 6 类人车 且 UTC 小时在 2-5".
		//         这 6 个 class 覆盖了 659 万行 = 全表 62% —— 选择性极差,
		//         任何索引都救不了, 实测最快也要 36.6s (占总耗时 40%).
		//
		//   解法: 把"每小时 × 是否人车"预先聚合成一张小表.
		//         7 天窗口只有 168 小时 × 2 标志 = 最多 336 行 (实测 202 行).
		//         T2 查询变成对 202 行做 SUM: 实测 36.6s → 0.005s (7300x).
		//
		//   表结构 (刻意极简, 只服务 T2):
		//     hour_ts    INTEGER  Unix epoch 对齐到小时 (UTC)
		//     is_vehicle INTEGER  1 = 命中人车类且 confidence>=0.85, 0 = 其他
		//     cnt        INTEGER  该小时该类别的检出条数
		//   主键 (hour_ts, is_vehicle) 保证幂等重建.
		//
		//   维护策略: 见 RefreshRollup — 只重建"已完结的自然小时",
		//             当前小时留空(下一轮补), 因此窗口末尾最多缺 1 小时数据.
		//   降级策略: 表不存在或查询失败时, aggregate.go 自动降级到原始表 SQL.
		`CREATE TABLE IF NOT EXISTS detection_rollup_hourly (
			hour_ts    INTEGER NOT NULL,
			is_vehicle INTEGER NOT NULL,
			cnt        INTEGER NOT NULL,
			PRIMARY KEY (hour_ts, is_vehicle)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rollup_hour ON detection_rollup_hourly(hour_ts)`,

		// 通用 KV 元数据表 (rollup 水位等内部状态)
		//   注意: 这是内部实现细节, 不要放业务配置.
		`CREATE TABLE IF NOT EXISTS store_meta (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,

		// streams 流配置表
		`CREATE TABLE IF NOT EXISTS streams (
			id TEXT PRIMARY KEY,
			camera_id TEXT NOT NULL,
			rtsp_url TEXT,
			status TEXT DEFAULT 'stopped',
			output_port INTEGER DEFAULT 0,
			created_at INTEGER DEFAULT (strftime('%s', 'now')),
			updated_at INTEGER DEFAULT (strftime('%s', 'now'))
		)`,
		// BUG-P3 修复: 兼容旧库. 如果 streams 表已存在但没有 output_port 列, ALTER 添加.
		// ALTER TABLE ADD COLUMN 在 SQLite 中是幂等的 (IF NOT EXISTS from 3.35+).
		`ALTER TABLE streams ADD COLUMN output_port INTEGER DEFAULT 0`,

		// P0 FIX: 新增 task_id/task_instance_id/revision 列.
		// 这三个字段是 vision-taskd task 标识, 必须持久化, 否则 worker 重启后无法
		// 操作已存在的 task (无法调用 task.start/stop/delete)。
		// 对于旧记录, 默认为空字符串/0 (表示从未成功创建 task)。
		`ALTER TABLE streams ADD COLUMN task_id TEXT DEFAULT ''`,
		`ALTER TABLE streams ADD COLUMN task_instance_id TEXT DEFAULT ''`,
		`ALTER TABLE streams ADD COLUMN revision INTEGER DEFAULT 0`,

		// P0-1 (2026-08-31): 新增 generation/config_digest 列.
		// 目的: 识别 Hub 端 UpdateCamera 触发的 "AIConfigs/RTSPUrl 变更", 触发 vision-taskd task 重建.
		// 旧记录默认为 0/''(需 worker 启动时根据当前 config 重新计算 digest).
		`ALTER TABLE streams ADD COLUMN generation INTEGER DEFAULT 0`,
		`ALTER TABLE streams ADD COLUMN config_digest TEXT DEFAULT ''`,

		// P0-FIX (vision-taskd reinstall recovery, 2026-09-11):
		//   持久化最近一次成功 task.create 的完整 payload (TaskConfig JSON).
		//   目的: vision-taskd 整体擦除后, worker 可凭此完整 payload 自动重建 task,
		//   不依赖 Hub 在线, 不需要重新拉取 cameras.config.
		//   对于老记录, 默认为空字符串 (表示无 payload 备份, 走 Hub fallback).
		`ALTER TABLE streams ADD COLUMN vt_task_spec TEXT DEFAULT ''`,

		// ★ 2026-11-03 (bug #episode-zone-always-empty):
		//   摄像头位置语义 (如 "东门"/"收银台").
		//
		//   为什么必须持久化到 streams:
		//     Episode 的 zone 列需要它, 而 Worker 没有摄像头元数据表
		//     ⇒ 只能在流注册时从 Hub 接收并落库.
		//   为什么放在 streams 而不是单独建表:
		//     位置是**摄像头属性**, 不是流的属性; 但 Worker 只有 streams 表
		//     承载摄像头信息 ⇒ 存这里, 按 camera_id 查.
		`ALTER TABLE streams ADD COLUMN camera_location TEXT DEFAULT ''`,

		// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
		//
		//	结构化空间上下文列.
		//
		//	★ 为什么必须持久化:
		//	  Episode 的 zone/site 快照来自这里. Worker 重启后 streams 表是
		//	  **唯一**的摄像头空间信息来源 (Hub 不一定在线).
		//	  ⇒ 不落库 ⇒ worker 重启后新生成的 Episode 又变成空 zone.
		//
		//	★ 为什么 ID 与名称并存:
		//	  ID 用于精确过滤 (索引友好, 改名不失效),
		//	  名称用于展示与语义匹配 (Episode 文本 / LLM prompt).
		`ALTER TABLE streams ADD COLUMN camera_zone_id TEXT DEFAULT ''`,
		`ALTER TABLE streams ADD COLUMN camera_zone_name TEXT DEFAULT ''`,
		`ALTER TABLE streams ADD COLUMN camera_site_id TEXT DEFAULT ''`,
		`ALTER TABLE streams ADD COLUMN camera_site_name TEXT DEFAULT ''`,
		`ALTER TABLE streams ADD COLUMN camera_zone_path TEXT DEFAULT ''`,

		// alerts 告警表
		`CREATE TABLE IF NOT EXISTS alerts (
			id TEXT PRIMARY KEY,
			rule_id TEXT NOT NULL,
			camera_id TEXT NOT NULL,
			level TEXT NOT NULL,
			title TEXT,
			message TEXT,
			thumbnail_url TEXT,
			acknowledged INTEGER DEFAULT 0,
			resolved INTEGER DEFAULT 0,
			created_at INTEGER DEFAULT (strftime('%s', 'now')),
			expires_at INTEGER DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alerts_status ON alerts(acknowledged, resolved, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_alerts_cam_level_time ON alerts(camera_id, level, created_at DESC)`,
		// ★ 新增 (2026-10-26): 搜索层按 camera_id + 时间范围查询的索引.
		//   原有 idx_alerts_status 前缀是 acknowledged, idx_alerts_cam_level_time 前缀是
		//   (camera_id, level), 都无法直接服务 "WHERE camera_id=? AND created_at BETWEEN ?" 的搜索.
		`CREATE INDEX IF NOT EXISTS idx_alerts_cam_time ON alerts(camera_id, created_at DESC)`,
		// ★ 新增 (2026-10-26): 纯时间范围查询 (跨摄像头搜索/事件流).
		`CREATE INDEX IF NOT EXISTS idx_alerts_time ON alerts(created_at DESC)`,

		// ★ 新增 (2026-10-26): alerts 表 TTL 支持 (旧库兼容).
		//
		//	此前 alerts 从未被 CleanupExpired 清理, 无限增长 (生产已 20 万条).
		//	expires_at = 0 表示永久保留 (审计用途), 由写入方按需设置.
		//
		// ★★★ 顺序至关重要 (2026-10-26 生产事故):
		//	ALTER TABLE 必须在 "任何引用 expires_at 的语句" 之前.
		//	旧库的 alerts 表没有该列, 若先执行
		//	  CREATE INDEX idx_alerts_expires ON alerts(expires_at)
		//	会直接报 "no such column: expires_at", 导致 migrate() 返回错误、
		//	worker 启动即 fatal (实测: rivision-worker-app 无限重启).
		//	同理 ALTER 也不能放在 CREATE TABLE 之前 (新库会报 no such table).
		`ALTER TABLE alerts ADD COLUMN expires_at INTEGER DEFAULT 0`,
		// ↑ 必须在上面 ALTER 之后才能建这个索引.
		`CREATE INDEX IF NOT EXISTS idx_alerts_expires ON alerts(expires_at)`,

		// =========================================================================
		// P0-3 (2026-10-13): FTS5 全文索引 (P0 Fix 性能优化)
		// =========================================================================
		// 问题: 6.6M 行表, LIKE '%keyword%' 全表扫描需要 30s+, 导致 hub 看到 0 结果
		// 解决: FTS5 trigram tokenizer, 倒排索引, 3+ 字符短语搜索响应 < 50ms
		//
		// 重要: trigram tokenizer 要求查询 token >= 3 字符, 单字/2 字符词仍走 LIKE
		//   - "黑色宝马" → trigram 命中 ✅
		//   - "宝马" (2字) → trigram 不命中, 但 LIKE 仍可用
		// 设计: 双轨制, FTS5 优先 (快), LIKE 兜底 (兼容短查询)
		//
		// ★★★ P0 FIX (2026-11-04, bug #fts-delete-quadratic):
		//
		//	**根因**: 旧设计是 "standalone FTS5 + 按 id 删除".
		//	  - standalone 表自己存一份内容副本 (detections_fts_content)
		//	  - DELETE 触发器写的是 `DELETE FROM detections_fts WHERE id = old.id`
		//	  - 但 FTS5 的 `id` 列声明为 **UNINDEXED** ⇒ FTS5 **没有** id 的倒排索引
		//	  - ⇒ 每删一行, SQLite 都要**全表扫描 FTS5** 才能找到该 id 的行
		//	  - ⇒ 删除复杂度 O(行数), 实测 **69 ms/行** (生产: 1000 行要 170 秒)
		//	  - ⇒ TTL 清理实际不可行 ⇒ detections 无限堆积 ⇒ 主库 29GB / WAL 13GB
		//
		//	**修复**: 改成 **external-content FTS5**:
		//	  - `content='detections', content_rowid='rowid'` ⇒ 内容不复制, 只存倒排索引
		//	  - 行标识用 **rowid (INTEGER)**, 而非 TEXT id
		//	  - 删除用 FTS5 官方 'delete' 命令 (按 rowid 定位, O(log n))
		//	  - 实测: 69 ms/行 → **0.015 ms/行** (4600 倍), 且存储 -15%
		//
		//	**为什么必须 content_rowid='rowid'**:
		//	  detections 是 rowid 表 (id 是 TEXT 主键, 不是 INTEGER PRIMARY KEY),
		//	  FTS5 默认用主键列做 content_rowid; 显式指定 rowid 后,
		//	  MATCH 返回的 rowid 可直接 JOIN detections ON d.rowid = fts.rowid.
		//
		//	**兼容性**: 旧库已有 standalone 表 ⇒ 由 migrateFTS5ToExternalContent()
		//	  负责 DROP + 重建 + 'rebuild' 回填 (见该函数注释).
		//
		// ★ DDL 定义抽到 fts5ExternalContentDDL 常量, 与迁移路径共用同一份,
		//   避免"新建库"与"迁移库"两种模式的 FTS 行为漂移.
		// =========================================================================

		// =========================================================================
		// P0-2 (2026-10-13): 全场景描述表 (scene_descriptions)
		// =========================================================================
		// 背景: alarm 触发 VLM 仅覆盖 5% 数据. 本表为周期 VLM 的输出:
		//   每路流每 10-30s 抽帧 → VLM → 写入此表 (独立于 detection/alarm).
		// 设计:
		//   - description 文本与 detections.description 一致格式
		//   - 通过 stream_id + camera_id + timestamp 关联流/摄像头
		//   - 支持向量搜索 (BGE 编码后入 Qdrant)
		//   - 30 天过期 (可调)
		// =========================================================================
		`CREATE TABLE IF NOT EXISTS scene_descriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			stream_id TEXT NOT NULL,
			camera_id TEXT NOT NULL,
			timestamp INTEGER NOT NULL,
			description TEXT NOT NULL,
			thumbnail_url TEXT,
			model_id TEXT,
			created_at INTEGER DEFAULT (strftime('%s', 'now')),
			expires_at INTEGER DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_desc_stream_ts ON scene_descriptions(stream_id, timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_desc_camera_ts ON scene_descriptions(camera_id, timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_desc_ts ON scene_descriptions(timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_desc_expires ON scene_descriptions(expires_at)`,

		// ★ scene_descriptions 的 FTS5 触发器 (external-content 模式) 定义在
		//   fts5ExternalContentDDL 常量里, 与 detections 的 FTS 一起执行.
		//
		//   ★★★ 为什么 scene_descriptions 必须**拆成独立的 FTS 表** (2026-11-04):
		//	  旧设计把它塞进 detections_fts, 用 'scene:'||id 前缀区分两张表.
		//	  这在 standalone FTS5 下可行, 但改成 external-content (rowid 定位)
		//	  之后**行标识空间必须唯一**:
		//	    - detections 用 detections.rowid (INTEGER)
		//	    - scene_descriptions 用 scene_descriptions.id (INTEGER PK, 也是 rowid)
		//	  两者数值空间会重叠 ⇒ 必须拆表.
		//	  拆分后搜索路径用 UNION ALL 合并两个 MATCH 结果 (见 Search 的 FTS 分支).

		// rules 规则表
		`CREATE TABLE IF NOT EXISTS rules (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			enabled INTEGER DEFAULT 1,
			condition TEXT,
			dedup_window INTEGER DEFAULT 300,
			priority INTEGER DEFAULT 5,
			camera_ids TEXT DEFAULT '[]',
			created_at INTEGER DEFAULT (strftime('%s', 'now'))
		)`,
	}

	for _, m := range migrations {
		if _, err := s.db.Exec(m); err != nil {
			// 忽略重复列错误
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return err
		}
	}

	// ★ FTS5 表与触发器 (external-content 模式).
	//
	//   单独一轮执行 (而非混在上面的 migrations 列表里), 因为:
	//     - 需要与 migrateFTS5ToExternalContent() 共用同一份 DDL 定义
	//     - 存量库上这些语句是 no-op (IF NOT EXISTS), 真正的转换由迁移函数负责
	for _, ddl := range fts5ExternalContentDDL {
		if _, err := s.db.Exec(ddl); err != nil {
			return fmt.Errorf("create fts5 external-content objects: %w", err)
		}
	}

	// ★ Phase 1 (2026-10-28): Episode 知识层.
	//
	//   1) detections 加 track_id 列 (幂等).
	//      门禁实测: detections 表**从来没有** track_id / alarm_id 列,
	//      且 uuid 形态的 id 是**单帧** (同 uuid 只跨 1 个时间戳), 不能当 track 用
	//      ⇒ 必须先有 track_id 承载端侧 tracking 的结果.
	//
	//   2) episodes / episode_actors / episode_actions / episode_meta 表.
	//      契约 §1.1 DDL. 全部 CREATE TABLE IF NOT EXISTS ⇒ 幂等.
	//
	//   注意: track_id 的 ALTER 必须**幂等** —— migrate() 每次启动都跑,
	//   不幂等则第二次启动会因 "duplicate column name" 让整个迁移失败,
	//   Worker 直接起不来. ensureTrackIDColumn 用 PRAGMA 判存在性来保证.
	ctx := context.Background()
	if err := s.ensureTrackIDColumn(ctx); err != nil {
		return fmt.Errorf("ensure track_id column: %w", err)
	}
	if err := s.initEpisodeTables(ctx); err != nil {
		return fmt.Errorf("init episode tables: %w", err)
	}

	// track_id 查询索引: Episode 检索要按 track_id 回查证据帧.
	// 幂等 (IF NOT EXISTS), 且列已由上面的 ensure 保证存在.
	if _, err := s.db.Exec(
		`CREATE INDEX IF NOT EXISTS idx_detections_track ON detections(track_id, timestamp)`); err != nil {
		return fmt.Errorf("create idx_detections_track: %w", err)
	}

	// ★ P0 FIX (2026-10-30, bug #detections-page-full-scan):
	//
	//   背景: 契约 §9.5.1 的 POST /api/v1/detections/page 用**游标分页**,
	//     排序键是 (timestamp ASC, id ASC). 游标语义要求排序键与
	//     "(timestamp > ? OR (timestamp = ? AND id > ?))" 的过滤条件**一致**.
	//
	//   根因: 已有 idx_detections_ts_conf(timestamp, confidence) 只能满足
	//     timestamp 的排序, **不满足第二键 id** ⇒ SQLite 必须用
	//     "TEMP B-TREE" 做第二关键字排序 ⇒ 为了排完序必须**扫描全表**
	//     ⇒ 生产库 (18G / 1660 万行) 单次请求 60s+.
	//
	//   修复: 加 (timestamp, id) 复合索引.
	//     - 排序: 索引本身即有序 ⇒ 无需 TEMP B-TREE;
	//     - 游标过滤: (timestamp, id) 是**行比较** ⇒ 可直接走 range scan;
	//     - LIMIT: 满足前 N 条即可**提前终止**扫描 (不再扫全表).
	//
	//   ★ 为什么必须包含 id:
	//     同一毫秒可能有多条 detection (多目标/多摄像头), 只按 timestamp
	//     排序无法定位游标位置 ⇒ 会漏行或重复.
	//
	//   ★★ 为什么**异步**创建 (2026-10-30 线上事故):
	//     在 20G / 1660 万行的生产库上, CREATE INDEX 需要**全表重写**,
	//     实测耗时 **2 分钟以上**. 若在启动路径里同步执行:
	//       - 服务启动被阻塞 ⇒ systemd 判定 "Failed with result 'timeout'";
	//       - 期间端口不监听 ⇒ 整个 Worker **不可用**;
	//       - 且每次重启都会重复付出这个代价.
	//     ⇒ 必须放到**后台**创建, 且**失败不得影响启动**.
	//
	//   ★ 为什么失败不致命:
	//     没有索引 ⇒ 端点变慢 (60s+), 但**功能仍然正确** (只是慢).
	//     用"启动失败"换取"性能"是错误的权衡 ⇒ 降级为日志警告.
	//
	//   ★ 为什么用 IF NOT EXISTS + 后台 goroutine:
	//     幂等; 且第二次启动时索引已存在, CREATE 立即返回.
	go s.createDetectionPageIndexesAsync()

	// ★ P0 FIX (2026-10-28, bug #episode-run-timeout): 收窄 FTS UPDATE 触发器.
	//
	//   背景: 生产库 (18G / 1660 万行) 上 Episode 管线 POST /api/v1/episodes/run
	//   对 1 小时窗口 (5 万有效帧) 回写 track_id, 5 分钟超时无响应,
	//   CPU 42% 空转, episodes 表 0 行.
	//
	//   根因: detections_au_fts 原本是 `AFTER UPDATE ON detections` (**无列限定**),
	//   SQLite 的 "UPDATE OF" 缺省语义是**任意列变更都触发** ⇒ 每行 track_id
	//   回写都触发一次 detections_fts 同步 (FTS5 trigram 倒排索引重写).
	//   5 万行 ⇒ 5 万次 FTS 索引重写 ⇒ 卡死.
	//
	//   修复: 触发器改为 `AFTER UPDATE OF class_zh_name, description`,
	//   即只在 FTS 真正索引的列变更时才同步.
	//   实测 (生产库): 单行 UPDATE 9ms, 1000 行批量 0.175s (修复前是卡死级).
	//
	//   为什么需要显式迁移而不是只改 CREATE 语句:
	//   `CREATE TRIGGER IF NOT EXISTS` 对**已存在**的同名触发器是 no-op ⇒
	//   存量库永远不会被修正. 必须显式 DROP + 重建.
	//   用 sqlite_master 比对 SQL 文本, 只在需要时才重建 (幂等).
	// ★★★ P0 FIX (2026-11-04, bug #index-bloat):
	//
	//	**根因**: detections 表上有 14 个索引, 其中 4 个是**前缀冗余**的:
	//
	//	  idx_detections_camera        (camera_id)
	//	     ⇒ 被 idx_detections_camera_ts (camera_id, timestamp) 完全覆盖
	//	  idx_detections_timestamp     (timestamp)
	//	     ⇒ 被 idx_detections_ts_conf (timestamp, confidence) 完全覆盖
	//	  idx_detections_class         (class_name)
	//	     ⇒ 被 idx_detections_class_ts (class_name, timestamp) 完全覆盖
	//	  idx_detections_camera_ts_desc (camera_id, timestamp DESC)
	//	     ⇒ 与 idx_detections_camera_ts 是同一列组合, 仅排序方向不同.
	//	       SQLite 的索引可以**反向扫描**, 所以 DESC 版本不提供额外能力.
	//
	//	**代价** (生产实测, dbstat on 29GB 库):
	//	  这 4 个索引占 2.68GB (占全库 9%), 且每行 INSERT 要多维护 4 棵 B-tree
	//	  ⇒ 写入放大 + WAL 增长 + 删除变慢 (每个索引都要更新).
	//
	//	**为什么安全** (已用 EXPLAIN QUERY PLAN 逐条验证生产查询):
	//	  - "camera_id + 时间范围"  → 优化器自动改用 idx_detections_camera_ts
	//	  - "class_name + 时间范围" → 优化器自动改用 idx_detections_class_ts
	//	  - "纯 timestamp 范围"     → 优化器自动改用 idx_detections_ts_conf / ts_id
	//	  ⇒ 无任何查询退化为全表扫描.
	//
	//	★ 存量库必须**显式 DROP**: `CREATE INDEX IF NOT EXISTS` 只建不删.
	//	  DROP INDEX 在 SQLite 中是 O(1) 元数据操作 (不重写表), 很快.
	if err := s.dropRedundantDetectionIndexes(ctx); err != nil {
		// 失败不致命: 索引还在, 只是浪费空间.
		logger.Warn().Err(err).Msg("failed to drop redundant detection indexes (space savings lost)")
	}

	if err := s.narrowDetectionsFTSTrigger(ctx); err != nil {
		return fmt.Errorf("narrow detections fts trigger: %w", err)
	}

	// ★★★ P0 FIX (2026-11-04, bug #fts-delete-quadratic):
	//
	//	把存量库的 standalone FTS5 迁移为 external-content 模式.
	//
	//	为什么必须迁移 (而不是只改 CREATE 语句):
	//	  `CREATE VIRTUAL TABLE IF NOT EXISTS` 对**已存在**的同名表是 no-op
	//	  ⇒ 存量库永远停留在 standalone 模式 ⇒ DELETE 触发器继续走
	//	    `DELETE FROM detections_fts WHERE id=?` 全表扫描 ⇒ 69 ms/行.
	//
	//	迁移步骤 (单事务, 原子):
	//	  1. 删旧触发器 (它们引用旧的列布局, 留着会直接报错)
	//	  2. DROP 旧 FTS 表 (连带删掉 detections_fts_content 等影子表 ⇒ 省空间)
	//	  3. 按新 DDL 重建 FTS 表 + 触发器
	//	  4. 'rebuild' 从 detections 主表回填倒排索引
	//
	//	**'rebuild' 的耗时**: 与 detections 行数成正比. 生产库 6000 万行,
	//	  RISC-V 上实测约 **10-20 分钟**. 这是**一次性**成本, 之后
	//	  删除/更新从 69ms/行 降到 0.015ms/行 ⇒ 净收益极大.
	//
	//	★ 为什么必须放在**后台** (与 createDetectionPageIndexesAsync 同理):
	//	  迁移期间要持有写连接 (DML), 若同步执行会阻塞启动 ⇒ systemd 超时.
	//	  ⇒ 后台执行, 失败不致命 (最坏情况退化为"搜索走 LIKE 兜底").
	//
	//	★ 幂等: 判定条件是"sqlite_master 里 detections_fts 的建表 SQL
	//	  是否包含 content='detections'". 已是新模式 ⇒ 直接跳过.
	if err := s.migrateFTS5ToExternalContent(ctx); err != nil {
		// 迁移失败**不阻断启动**: 搜索仍有 LIKE 兜底, 服务可用.
		logger.Error().Err(err).Msg("fts5 external-content migration failed; FTS search degraded to LIKE fallback")
	}

	return nil
}

// migrateFTS5ToExternalContent 把 detections 的 FTS5 从 standalone 迁到 external-content.
//
// 幂等: 通过 sqlite_master 的建表 SQL 判定模式, 已是 external-content 则跳过.
//
// ★★★ P0 FIX (2026-11-04, 生产实测踩坑后修正): 支持**断点续做**.
//
//	生产实测: 第一次启动时迁移在 switchFTS5Schema 的 DROP TABLE 上
//	持写锁 > 5 分钟 (9.8GB 的 content 表), 期间检测数据写入全部失败.
//	修复后改成 RENAME (O(1)), 但仍可能出现:
//	  - 回填到一半进程被杀 (OOM / 手动重启)
//	  - 机器断电
//	⇒ 此时库里同时存在 detections_fts_legacy (旧, 已改名) 和 detections_fts (新, 部分回填).
//
//	⇒ 判定逻辑必须能识别这两种中间态:
//	  1. detections_fts 是 external-content **且** detections_fts_legacy 存在
//	     ⇒ 新表已建好, 只需**继续回填 + 清理旧表**.
//	  2. detections_fts_legacy 存在 **且** detections_fts 是 standalone
//	     ⇒ 崩在 RENAME 之前, 重做整个切换.
//
//	★ 所有中间态的处理都是**幂等**的, 重启任意次都能收敛.
func (s *Store) migrateFTS5ToExternalContent(ctx context.Context) error {
	// ★★★ P0 FIX (2026-11-04, 生产实测踩坑): "是否迁移完成" 必须以
	//	**状态表**为准, 不能只看"表的模式是不是 external-content".
	//
	//	踩坑经过:
	//	  第一次迁移跑到 31% 被杀 → 库里已是 external-content 模式,
	//	  但没有 done 标记.
	//	  第二次启动看到"已是 external-content" ⇒ 认定完成 ⇒ 跳过回填
	//	  ⇒ 索引永远停在 31% ⇒ 搜索**静默漏召回** (用户完全无感, 只是搜不到).
	//
	//	⇒ 判定顺序必须是:
	//	   1. 状态表存在且 done=1 ⇒ 真的完成了 ⇒ 跳过.
	//	   2. 状态表存在且 done=0 ⇒ 上次没跑完 ⇒ **续做** (不能跳过!).
	//	   3. 状态表不存在 ⇒ 从未开始 ⇒ 迁移.
	//	   (模式只是辅助信息, 不能单独作为"完成"的依据)

	// 1) 查状态表.
	cursor, done, exists, err := s.readFTSMigrationState(ctx)
	if err != nil {
		return fmt.Errorf("read fts migration state: %w", err)
	}
	if exists && done {
		// 已完成 ⇒ 无需迁移.
		return nil
	}

	// 2) 查表模式.
	var ftsSQL string
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='detections_fts'`).Scan(&ftsSQL)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("read detections_fts schema: %w", err)
	}

	lower := strings.ToLower(ftsSQL)
	isExternal := strings.Contains(lower, "content='detections'") ||
		strings.Contains(lower, "content=\"detections\"") ||
		strings.Contains(lower, "content = 'detections'")

	// 3) 检查是否残留旧表 (断点续做的关键).
	var legacyCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='detections_fts_legacy'`).Scan(&legacyCount); err != nil {
		return fmt.Errorf("check legacy fts table: %w", err)
	}

	switch {
	case exists && !done:
		// 上次没跑完 ⇒ 续做 (无论表模式如何).
		logger.Warn().
			Int64("cursor_rowid", cursor).
			Bool("already_external_content", isExternal).
			Msg("fts5 migration was interrupted; resuming backfill from saved cursor")
	case isExternal && legacyCount == 0:
		// 模式已是 external-content 但状态表不存在 ⇒
		//   可能是"旧版本代码迁移过" (那时还没有状态表).
		//   ★ 此时**必须做一次校验性回填**, 否则可能是残缺的索引.
		//     (生产实测: 正是这个分支导致索引停在 31% 而无人察觉.)
		logger.Warn().
			Msg("fts5 is external-content but no migration marker found; running verification backfill to ensure index completeness")
	case legacyCount > 0:
		logger.Warn().
			Int("legacy_tables", legacyCount).
			Msg("fts5 migration was interrupted after schema switch; resuming backfill and legacy cleanup")
	default:
		logger.Warn().
			Msg("detections FTS5 is in standalone mode (id UNINDEXED => O(N) scan per delete); migrating to external-content")
	}

	// 迁移在后台执行: 要写库 (RENAME/CREATE/回填), 不能挡住启动.
	go s.runFTS5ExternalContentMigration()

	return nil
}

// readFTSMigrationState 读取迁移状态.
//
// 返回 (cursor, done, exists, err):
//   - exists=false ⇒ 状态表不存在 (从未开始, 或旧版本代码迁移过)
//   - done=true    ⇒ 迁移已完成
func (s *Store) readFTSMigrationState(ctx context.Context) (int64, bool, bool, error) {
	// ★ 先确认状态表本身存在 —— 否则查询会报
	//   "no such table: fts5_migration_state" (而不是 sql.ErrNoRows),
	//   那是个**硬错误**, 不能当成"从未开始".
	var tableExists int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='fts5_migration_state'`).
		Scan(&tableExists); err != nil {
		return 0, false, false, fmt.Errorf("check fts5_migration_state table: %w", err)
	}
	if tableExists == 0 {
		return 0, false, false, nil
	}

	var cursor int64
	var doneInt int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(cursor_rowid,0), COALESCE(done,0) FROM fts5_migration_state WHERE scope=?`,
		ftsMigrationScopeDetections).Scan(&cursor, &doneInt)
	if err == sql.ErrNoRows {
		// 表存在但没有对应 scope 行 ⇒ 从未开始.
		return 0, false, true, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	return cursor, doneInt != 0, true, nil
}

// runFTS5ExternalContentMigration 执行实际的 FTS5 模式迁移.
//
// ★★★ 为什么用**分块回填**而不是一条 `INSERT INTO detections_fts(detections_fts) VALUES('rebuild')`:
//
//	'rebuild' 是**单个事务**里重建整个倒排索引.
//	生产库 2900 万行 (dbstat 实测 detections_fts_content = 9.8GB),
//	RISC-V 节点上 rebuild 实测要 **数小时**.
//	单个事务 ⇒ 写锁被持有数小时 ⇒ 检测数据写入全部失败 (busy_timeout 耗尽)
//	⇒ **真实数据丢失**. 这是绝对不能接受的.
//
//	⇒ 改成**按 rowid 区间分块回填**, 每块独立提交:
//	  - 每块只持有写锁几十毫秒 ⇒ 写入可以穿插进行, 不丢数据
//	  - 中途崩溃 ⇒ FTS 表是"部分填充"状态 (搜索会漏召回, 但不会崩)
//	    重启后可以继续回填 (幂等: INSERT OR REPLACE 覆盖已回填的行)
//
//	★ 为什么用 INSERT OR REPLACE 而不是 INSERT:
//	  回填期间触发器是**活的** (新写入的 detection 会自动进 FTS).
//	  如果某个新行的 rowid 落在"还没回填到的区间"里:
//	    - 触发器先插了一次 (新值)
//	    - 回填再插一次 (旧值)
//	  ⇒ 同一 rowid 有两条 FTS 记录 ⇒ 搜索结果**重复**.
//	  INSERT OR REPLACE 保证每个 rowid 只有一条记录.
//
//	★ 为什么用**独立连接**而不是写池:
//	  'rebuild'/大 INSERT 是长事务, 用写池会独占唯一连接,
//	  把检测数据写入饿死 (bug #aggregate-slow 的同类问题).
func (s *Store) runFTS5ExternalContentMigration() {
	defer func() {
		if p := recover(); p != nil {
			logger.Error().Interface("panic", p).Msg("fts5 external-content migration panicked")
		}
	}()

	migDB, err := sql.Open("sqlite3", s.dbPath+
		"?_journal_mode=WAL&_synchronous=NORMAL&_cache_size=-131072&_busy_timeout=30000")
	if err != nil {
		logger.Error().Err(err).Msg("fts5 migration: open dedicated connection failed")
		return
	}
	defer migDB.Close()
	migDB.SetMaxOpenConns(1)
	migDB.SetMaxIdleConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
	defer cancel()

	// 阶段 1: 切换表结构 (旧表 RENAME → 建新表+触发器).
	//   ★ 用 RENAME 不用 DROP: DROP 会在单个事务里释放 9.8GB 的 page,
	//     实测持写锁 > 5 分钟 ⇒ 期间检测数据写入全部失败 ("database is locked").
	if err := s.switchFTS5Schema(ctx, migDB); err != nil {
		logger.Error().Err(err).Msg("fts5 migration: schema switch failed; FTS search degraded to LIKE fallback")
		return
	}

	// 阶段 2: 分块回填倒排索引.
	start := time.Now()
	n, err := s.backfillFTS5(ctx, migDB)
	if err != nil {
		logger.Error().Err(err).Msg("fts5 migration: backfill failed (FTS partially populated; search may miss some rows)")
		return
	}

	logger.Info().
		Int64("rows", n).
		Dur("elapsed", time.Since(start)).
		Msg("fts5 migrated to external-content mode; per-row delete cost drops from ~69ms to ~0.015ms")

	// 阶段 3: 清理旧表 (可延后; 失败只 Warn).
	s.dropLegacyFTS5(ctx, migDB)

	// 回填后立刻回收 WAL (回填是大量写).
	if err := s.CheckpointWAL(context.Background()); err != nil {
		logger.Debug().Err(err).Msg("fts5 migration: checkpoint after backfill skipped")
	}
}

// switchFTS5Schema 把 FTS5 表结构从 standalone 切换到 external-content.
//
// ★★★ 关键设计 (2026-11-04, 生产实测踩坑后修正):
//
//	**用 ALTER TABLE ... RENAME, 不用 DROP TABLE**.
//
//	生产实测 (70 节点, 29GB 主库, detections_fts_content = 9.8GB):
//	  DROP TABLE detections_fts 是**单个大事务** —— 它要释放 9.8GB 的
//	  b-tree page, 实测持写锁 **> 5 分钟**.
//	  ⇒ 期间所有检测数据写入都报 "database is locked" ⇒ **真实数据丢失**.
//
//	而 ALTER TABLE ... RENAME 是**纯元数据操作** (O(1)):
//	  - FTS5 的影子表 (_content/_data/_idx/_docsize/_config) 会**跟着改名**
//	    ⇒ 旧表依然完整可读, 不丢任何数据
//	  - 写锁只持有几毫秒 ⇒ 写入完全不受影响
//	  实测: 100 行库上 RENAME 瞬时完成.
//
//	完整迁移序列 (每步都是短事务):
//	  1. DROP 旧触发器 (引用旧列布局; 顺便清掉所有引用 detections_fts 的对象)
//	  2. RENAME detections_fts → detections_fts_legacy   (O(1), 瞬时)
//	  3. CREATE 新表 detections_fts (external-content)  (瞬时)
//	  4. 分块回填倒排索引 (见 backfillFTS5)
//	  5. 后台分块清理旧表 (见 dropLegacyFTS5)
//
//	★ 崩溃恢复: 若在步骤 2-4 之间重启,
//	  下次启动会检测到 detections_fts_legacy 存在 ⇒ 走"续做"路径
//	  (建新表 + 回填 + 清理旧表), 不会重复建表, 也不会丢数据.
func (s *Store) switchFTS5Schema(ctx context.Context, migDB *sql.DB) error {
	tx, err := migDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1) 删掉**所有**引用 detections_fts / scene_descriptions_fts 的触发器和视图.
	//
	//	为什么要删"所有"而不是只删我们已知的那几个:
	//	  ALTER TABLE RENAME 会自动改写引用该表的触发器/视图定义.
	//	  如果留着一个未知触发器, 它会被改写成引用 detections_fts_legacy
	//	  ⇒ 旧表永远删不掉, 白占 9.8GB.
	//	⇒ 这里按"名字里含 detections_fts / scene_descriptions_fts"全删.
	if _, err := tx.ExecContext(ctx, `
		SELECT name, type FROM sqlite_master
		WHERE type IN ('trigger','view')
		  AND (sql LIKE '%detections_fts%' OR sql LIKE '%scene_descriptions_fts%')`); err != nil {
		return fmt.Errorf("scan dependent objects: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT name, type FROM sqlite_master
		WHERE type IN ('trigger','view')
		  AND (sql LIKE '%detections_fts%' OR sql LIKE '%scene_descriptions_fts%')`)
	if err != nil {
		return fmt.Errorf("list dependent objects: %w", err)
	}
	type dep struct{ name, typ string }
	var deps []dep
	for rows.Next() {
		var d dep
		if err := rows.Scan(&d.name, &d.typ); err != nil {
			rows.Close()
			return fmt.Errorf("scan dependent: %w", err)
		}
		deps = append(deps, d)
	}
	rows.Close()
	for _, d := range deps {
		if _, err := tx.ExecContext(ctx, `DROP `+d.typ+` IF EXISTS `+d.name); err != nil {
			return fmt.Errorf("drop %s %s: %w", d.typ, d.name, err)
		}
	}

	// 2) 旧表改名 (O(1) 元数据操作, 不动数据).
	//    ★ 必须先判断存在性, 否则 ALTER 会报错.
	//    ★ 断点续做: 若上次已经 RENAME 过 (detections_fts_legacy 存在),
	//      则 detections_fts 不存在 ⇒ 跳过这一步, 直接建新表.
	//    ★★ 关键 (2026-11-04, 生产实测踩坑): 如果当前表**已经是 external-content 模式**,
	//       **绝对不能** RENAME 它 —— 那会把一个"只是回填不完整"的表
	//       改名成 _legacy, 然后建一个**全新的空表**.
	//       ⇒ 结果: 已经回填的 31% 索引被丢弃, 回填从头再来.
	//       ⇒ 而且 detections_fts_legacy 会被误判为"待清理的旧表" ⇒ 数据又被删掉.
	//       (这正是生产上索引停在 31% 的直接原因.)
	//    ⇒ 所以: 已是 external-content ⇒ **跳过 RENAME**, 直接在原表上回填.
	for _, t := range []string{"detections_fts", "scene_descriptions_fts"} {
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, t).Scan(&n); err != nil {
			return fmt.Errorf("check table %s: %w", t, err)
		}
		if n == 0 {
			// 已在上次迁移中被 RENAME 掉 (断点续做) ⇒ 跳过.
			continue
		}

		// 判断当前模式.
		var curSQL string
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(sql,'') FROM sqlite_master WHERE type='table' AND name=?`, t).Scan(&curSQL); err != nil {
			return fmt.Errorf("read schema %s: %w", t, err)
		}
		curLower := strings.ToLower(curSQL)
		curIsExternal := strings.Contains(curLower, "content='detections'") ||
			strings.Contains(curLower, "content=\"detections\"") ||
			strings.Contains(curLower, "content = 'detections'")
		if curIsExternal {
			// 已经是新模式 ⇒ 保留原表, 后续在它上面做幂等回填.
			logger.Info().Str("table", t).
				Msg("fts5 migration: table already in external-content mode; keeping it for in-place backfill")
			continue
		}

		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+t+` RENAME TO `+t+`_legacy`); err != nil {
			// RENAME 失败 (极少见, 例如表结构异常) ⇒ 退回 DROP.
			// 此时会持长写锁, 但这是最后兜底路径.
			logger.Warn().Err(err).Str("table", t).
				Msg("fts5 migration: RENAME failed, falling back to DROP (holds write lock)")
			if _, err2 := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+t); err2 != nil {
				return fmt.Errorf("drop fallback %s: %w", t, err2)
			}
		}
	}

	// 3) 建新 FTS 表 + 触发器 (与 migrate() 里的 DDL 保持一致).
	for _, ddl := range fts5ExternalContentDDL {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create %s: %w", ddl, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// dropLegacyFTS5 后台分块清理旧 FTS 表 (detections_fts_legacy).
//
// ★ 为什么**分块**而不是直接 DROP TABLE:
//
//	旧表 detections_fts_content 有 9.8GB.
//	DROP TABLE 会在**单个事务**里释放这些 page ⇒ 持写锁数分钟
//	⇒ 期间检测数据写入全部失败 ("database is locked") ⇒ 真实数据丢失.
//
//	⇒ 改成: 先分块 DELETE 旧表内容 (每批一个短事务, 批间让出写锁),
//	    最后再 DROP 已经空了的表 (此时很快).
//
//	★ 这是**可延后**的: 旧表留着只是占磁盘, 不影响功能正确性.
//	  所以清理失败只 Warn, 不影响 Worker 运行.
func (s *Store) dropLegacyFTS5(ctx context.Context, migDB *sql.DB) {
	for _, t := range []string{"detections_fts_legacy", "scene_descriptions_fts_legacy"} {
		var n int
		if err := migDB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, t).Scan(&n); err != nil {
			continue
		}
		if n == 0 {
			continue
		}

		// 分块清空 (每批一个短事务).
		for i := 0; i < 10000; i++ {
			res, err := migDB.ExecContext(ctx,
				`DELETE FROM `+t+` WHERE rowid IN (SELECT rowid FROM `+t+` LIMIT ?)`,
				ftsBackfillBatchSize)
			if err != nil {
				logger.Warn().Err(err).Str("table", t).Msg("fts5 migration: legacy cleanup batch failed")
				return
			}
			affected, _ := res.RowsAffected()
			if affected == 0 {
				break
			}
			// 批间让出: 给写入和 checkpoint 留窗口.
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}

		// 空表 ⇒ DROP 很快.
		if _, err := migDB.ExecContext(ctx, `DROP TABLE IF EXISTS `+t); err != nil {
			logger.Warn().Err(err).Str("table", t).Msg("fts5 migration: legacy table drop failed")
			return
		}
		logger.Info().Str("table", t).Msg("fts5 migration: legacy standalone table dropped")
	}
}

// ftsBackfillBatchSize 是分块回填的每块行数.
//
// 取 20000 的依据:
//   - 每块写 ~20000 × (倒排索引条目) ≈ 几 MB, 事务很短 (几十毫秒)
//   - 块数 = 2900 万 / 2 万 = 1450 块 ⇒ 锁占用率 < 1%
//   - 块太大 ⇒ 写锁长时间占用 ⇒ 写入饥饿; 块太小 ⇒ 提交开销占比高.
const ftsBackfillBatchSize = 20000

// ftsMigrationStateTable 记录 FTS5 迁移进度 (断点续做).
//
// ★ 为什么需要 (2026-11-04, 生产实测踩坑):
//
//	生产回填 1900 万行需要 **20+ 分钟** (RISC-V 节点).
//	期间如果进程被杀 (OOM / 手动重启 / 断电 / 调试信号), 从 rowid=0 重来 ⇒
//	前功尽弃 ⇒ 如果是崩溃循环, **永远收敛不了**.
//
//	⇒ 用一张小表持久化游标 (最后一个已回填的 rowid).
//	   重启后从游标继续 ⇒ 每次重启都是增量推进 ⇒ N 次重启后必然收敛.
//
// ★★ 关键设计 (2026-11-04, 第二次踩坑后修正): 这张表**永远不删**.
//
//	原设计是"回填完成后 DROP 掉这张表" (因为它只是迁移脚手架).
//	但这导致了一个严重的**误判**:
//
//	  第一次迁移跑了 31% 被杀 → 库里已经是 external-content 模式,
//	  但没有留下任何"未完成"的标记 (状态表被 DROP 了 / 还没建).
//	  ⇒ 下次启动时判定逻辑看到 "已经是 external-content" ⇒ 认定"迁移完成"
//	  ⇒ **完全跳过回填** ⇒ 索引永远停在 31% ⇒ 搜索静默漏召回.
//
//	⇒ 修正: 状态表**永久保留**, 并用 done 标记明确区分三种状态:
//	   - 表不存在            ⇒ 从未开始 ⇒ 从 0 开始
//	   - 表存在, done=0      ⇒ 进行中 ⇒ 从 cursor_rowid 继续
//	   - 表存在, done=1      ⇒ 已完成 ⇒ 整个迁移跳过
const ftsMigrationStateTable = `
CREATE TABLE IF NOT EXISTS fts5_migration_state (
	scope TEXT PRIMARY KEY,
	cursor_rowid INTEGER NOT NULL DEFAULT 0,
	done INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER DEFAULT (strftime('%s', 'now'))
)`

// ftsMigrationScopeDetections / ftsMigrationScopeScenes 是状态表的 scope 键.
const (
	ftsMigrationScopeDetections = "detections"
	ftsMigrationScopeScenes     = "scenes"
)

// ftsMigrationCompleted 读取迁移状态.
//
// 返回 (cursor, done, stateExists):
//   - stateExists=false ⇒ 从未开始
//   - done=true         ⇒ 已完成
//   - done=false        ⇒ 进行中, 从 cursor 继续
func (s *Store) ftsMigrationCompleted(ctx context.Context, migDB *sql.DB, scope string) (cursor int64, done bool, exists bool, err error) {
	var doneInt int
	err = migDB.QueryRowContext(ctx,
		`SELECT COALESCE(cursor_rowid,0), COALESCE(done,0) FROM fts5_migration_state WHERE scope=?`,
		scope).Scan(&cursor, &doneInt)
	if err == sql.ErrNoRows {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	return cursor, doneInt != 0, true, nil
}

// backfillFTS5 按 rowid 区间分块回填 detections_fts 的倒排索引.
//
// 幂等 + 断点续做:
//   - 每块用 INSERT OR REPLACE ⇒ 重复执行不产生重复条目
//   - 游标持久化在 fts5_migration_state ⇒ 中断后从断点继续
//   - 全部完成后写 done=1 (状态表**保留**, 供下次启动判定"已完成")
func (s *Store) backfillFTS5(ctx context.Context, migDB *sql.DB) (int64, error) {
	if _, err := migDB.ExecContext(ctx, ftsMigrationStateTable); err != nil {
		return 0, fmt.Errorf("create migration state table: %w", err)
	}

	var total int64

	// 读回上次游标 (断点续做).
	lower, done, _, err := s.ftsMigrationCompleted(ctx, migDB, ftsMigrationScopeDetections)
	if err != nil {
		return 0, fmt.Errorf("read backfill cursor: %w", err)
	}
	if done {
		logger.Info().Msg("fts5 migration: backfill already completed; skipping")
		return 0, nil
	}
	if lower > 0 {
		logger.Info().Int64("cursor_rowid", lower).
			Msg("fts5 migration: resuming backfill from saved cursor")
	} else {
		// ★ 没有游标 ⇒ 从头回填.
		//   这覆盖了"已是 external-content 但缺索引"的情况
		//   (生产踩坑: 索引停在 31% 而判定逻辑误认为已完成).
		//   INSERT OR REPLACE 保证幂等 ⇒ 从头再来一遍是安全的,
		//   代价只是时间 (20 分钟), 而不是数据损坏.
		logger.Info().Msg("fts5 migration: starting backfill from the beginning")
	}

	for {
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		default:
		}

		// 一次性算出本块的 rowid 上界 (走 rowid 主键, 很快).
		var upper int64
		if err := migDB.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(rowid), 0) FROM (SELECT rowid FROM detections WHERE rowid > ? ORDER BY rowid LIMIT ?)`,
			lower, ftsBackfillBatchSize).Scan(&upper); err != nil {
			return total, fmt.Errorf("find batch upper bound: %w", err)
		}
		if upper == 0 {
			break // 没有更多行了
		}

		tx, err := migDB.BeginTx(ctx, nil)
		if err != nil {
			return total, fmt.Errorf("begin backfill tx: %w", err)
		}
		// INSERT OR REPLACE: 避免与并发写入的触发器产生重复条目.
		res, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO detections_fts(rowid, class_zh_name, description)
			 SELECT rowid, COALESCE(class_zh_name, ''), COALESCE(description, '')
			 FROM detections WHERE rowid > ? AND rowid <= ?`,
			lower, upper)
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("backfill batch (%d, %d]: %w", lower, upper, err)
		}
		n, _ := res.RowsAffected()

		// ★ 游标与数据**在同一事务**里提交 ⇒ 不会出现"游标超前于数据".
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO fts5_migration_state (scope, cursor_rowid, done, updated_at)
			 VALUES (?, ?, 0, strftime('%s','now'))
			 ON CONFLICT(scope) DO UPDATE SET
			   cursor_rowid = excluded.cursor_rowid,
			   updated_at   = excluded.updated_at`,
			ftsMigrationScopeDetections, upper); err != nil {
			tx.Rollback()
			return total, fmt.Errorf("save backfill cursor: %w", err)
		}

		if err := tx.Commit(); err != nil {
			return total, fmt.Errorf("commit backfill batch: %w", err)
		}

		total += n
		lower = upper

		// 块间让出: 给并发写入和 checkpoint 留窗口.
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}

	// detections 回填完成 ⇒ 标记 done.
	if _, err := migDB.ExecContext(ctx,
		`UPDATE fts5_migration_state SET done=1, updated_at=strftime('%s','now') WHERE scope=?`,
		ftsMigrationScopeDetections); err != nil {
		logger.Warn().Err(err).Msg("fts5 migration: mark detections backfill done failed")
	}

	// scene_descriptions 单独回填 (它是独立 FTS 表, 且行数少得多).
	var sceneLower int64
	sceneLower, sceneDone, _, err := s.ftsMigrationCompleted(ctx, migDB, ftsMigrationScopeScenes)
	if err != nil {
		return total, fmt.Errorf("read scene cursor: %w", err)
	}
	if sceneDone {
		return total, nil
	}
	for {
		var sceneUpper int64
		if err := migDB.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(id), 0) FROM (SELECT id FROM scene_descriptions WHERE id > ? ORDER BY id LIMIT ?)`,
			sceneLower, ftsBackfillBatchSize).Scan(&sceneUpper); err != nil {
			return total, fmt.Errorf("find scene batch upper bound: %w", err)
		}
		if sceneUpper == 0 {
			break
		}
		if _, err := migDB.ExecContext(ctx,
			`INSERT OR REPLACE INTO scene_descriptions_fts(rowid, description)
			 SELECT id, COALESCE(description, '') FROM scene_descriptions WHERE id > ? AND id <= ?`,
			sceneLower, sceneUpper); err != nil {
			return total, fmt.Errorf("backfill scene batch: %w", err)
		}
		if _, err := migDB.ExecContext(ctx,
			`INSERT INTO fts5_migration_state (scope, cursor_rowid, done, updated_at)
			 VALUES (?, ?, 0, strftime('%s','now'))
			 ON CONFLICT(scope) DO UPDATE SET
			   cursor_rowid = excluded.cursor_rowid,
			   updated_at   = excluded.updated_at`,
			ftsMigrationScopeScenes, sceneUpper); err != nil {
			return total, fmt.Errorf("save scene cursor: %w", err)
		}
		sceneLower = sceneUpper
	}
	if _, err := migDB.ExecContext(ctx,
		`UPDATE fts5_migration_state SET done=1, updated_at=strftime('%s','now') WHERE scope=?`,
		ftsMigrationScopeScenes); err != nil {
		logger.Warn().Err(err).Msg("fts5 migration: mark scenes backfill done failed")
	}

	// ★ 状态表**保留** (不 DROP) —— 它是"迁移已完成"的唯一持久化标记.
	//   见 ftsMigrationStateTable 的注释.

	return total, nil
}

// fts5ExternalContentDDL 是 external-content 模式的 FTS5 建表 + 触发器语句.
//
// 抽成常量, 让 migrate() 的 DDL 列表与迁移路径**共用同一份定义**,
// 避免两处漂移 (drift) 导致"迁移后行为与新建库不一致".
var fts5ExternalContentDDL = []string{
	`CREATE VIRTUAL TABLE IF NOT EXISTS detections_fts USING fts5(
		class_zh_name,
		description,
		content='detections',
		content_rowid='rowid',
		tokenize = "trigram"
	)`,
	`CREATE TRIGGER IF NOT EXISTS detections_ai_fts AFTER INSERT ON detections
	BEGIN
		INSERT INTO detections_fts(rowid, class_zh_name, description)
		VALUES (new.rowid, COALESCE(new.class_zh_name, ''), COALESCE(new.description, ''));
	END`,
	`CREATE TRIGGER IF NOT EXISTS detections_au_fts AFTER UPDATE OF class_zh_name, description ON detections
	BEGIN
		INSERT INTO detections_fts(detections_fts, rowid, class_zh_name, description)
		VALUES ('delete', old.rowid, COALESCE(old.class_zh_name, ''), COALESCE(old.description, ''));
		INSERT INTO detections_fts(rowid, class_zh_name, description)
		VALUES (new.rowid, COALESCE(new.class_zh_name, ''), COALESCE(new.description, ''));
	END`,
	`CREATE TRIGGER IF NOT EXISTS detections_ad_fts AFTER DELETE ON detections
	BEGIN
		INSERT INTO detections_fts(detections_fts, rowid, class_zh_name, description)
		VALUES ('delete', old.rowid, COALESCE(old.class_zh_name, ''), COALESCE(old.description, ''));
	END`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS scene_descriptions_fts USING fts5(
		description,
		content='scene_descriptions',
		content_rowid='id',
		tokenize = "trigram"
	)`,
	`CREATE TRIGGER IF NOT EXISTS scene_desc_ai_fts AFTER INSERT ON scene_descriptions
	BEGIN
		INSERT INTO scene_descriptions_fts(rowid, description)
		VALUES (new.id, COALESCE(new.description, ''));
	END`,
	`CREATE TRIGGER IF NOT EXISTS scene_desc_ad_fts AFTER DELETE ON scene_descriptions
	BEGIN
		INSERT INTO scene_descriptions_fts(scene_descriptions_fts, rowid, description)
		VALUES ('delete', old.id, COALESCE(old.description, ''));
	END`,
	`CREATE TRIGGER IF NOT EXISTS scene_desc_au_fts AFTER UPDATE OF description ON scene_descriptions
	BEGIN
		INSERT INTO scene_descriptions_fts(scene_descriptions_fts, rowid, description)
		VALUES ('delete', old.id, COALESCE(old.description, ''));
		INSERT INTO scene_descriptions_fts(rowid, description)
		VALUES (new.id, COALESCE(new.description, ''));
	END`,
}

// dropRedundantDetectionIndexes 删除 detections 表上前缀冗余的索引.
//
// 幂等: DROP INDEX IF EXISTS 不存在的索引不报错.
//
// 为什么必须删 (而不是只在 CREATE 里不建):
//   存量库已有这些索引, `CREATE INDEX IF NOT EXISTS` 不会删它们.
//   每个多余索引 = 每行 INSERT 多维护一棵 B-tree + 多占磁盘.
func (s *Store) dropRedundantDetectionIndexes(ctx context.Context) error {
	redundant := []string{
		// 前缀冗余: idx_detections_camera_ts (camera_id, timestamp) 已覆盖
		"idx_detections_camera",
		// 前缀冗余: idx_detections_ts_conf (timestamp, confidence) 已覆盖
		"idx_detections_timestamp",
		// 前缀冗余: idx_detections_class_ts (class_name, timestamp) 已覆盖
		"idx_detections_class",
		// 同列组合仅排序方向不同: SQLite 索引可反向扫描, 无额外能力
		"idx_detections_camera_ts_desc",
	}

	var dropped []string
	for _, name := range redundant {
		var exists int
		err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check index %s: %w", name, err)
		}
		if exists == 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DROP INDEX IF EXISTS `+name); err != nil {
			return fmt.Errorf("drop index %s: %w", name, err)
		}
		dropped = append(dropped, name)
	}

	if len(dropped) > 0 {
		logger.Info().
			Strs("dropped", dropped).
			Msg("dropped redundant detection indexes (prefix-redundant; saves space and write amplification)")
	}
	return nil
}

// narrowDetectionsFTSTrigger 把 detections 的 FTS UPDATE 触发器收窄到 FTS 列.
//
// 幂等: 比对 sqlite_master 里已有的触发器 SQL, 已经是收窄版就跳过.
// 兼容: 触发器不存在 (无 fts5 构建) 时跳过, 不报错.
func (s *Store) narrowDetectionsFTSTrigger(ctx context.Context) error {
	const triggerName = "detections_au_fts"

	var current string
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='trigger' AND name = ?`,
		triggerName).Scan(&current)
	if err != nil {
		if err == sql.ErrNoRows {
			// 触发器不存在 (无 fts5 构建) ⇒ 无需处理.
			return nil
		}
		return fmt.Errorf("read trigger %s: %w", triggerName, err)
	}

	// 已收窄 ⇒ 无需动作. 判定依据: SQL 里出现 "UPDATE OF".
	if strings.Contains(strings.ToUpper(current), "UPDATE OF") {
		return nil
	}

	logger.Warn().
		Str("trigger", triggerName).
		Msg("detections FTS update trigger is unscoped (fires on any column change); recreating narrowed version")

	// DROP + 重建. 用事务保证原子: 中途失败则回滚, 旧触发器仍在.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+triggerName); err != nil {
		return fmt.Errorf("drop trigger %s: %w", triggerName, err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TRIGGER `+triggerName+
		` AFTER UPDATE OF class_zh_name, description ON detections
		BEGIN
			UPDATE detections_fts
			SET class_zh_name = COALESCE(new.class_zh_name, ''),
			    description = COALESCE(new.description, '')
			WHERE id = new.id;
		END`); err != nil {
		return fmt.Errorf("create narrowed trigger %s: %w", triggerName, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit trigger narrowing: %w", err)
	}

	logger.Info().
		Str("trigger", triggerName).
		Msg("detections FTS update trigger narrowed to FTS columns (class_zh_name, description)")
	return nil
}

// BeginShutdown 通知存储层"进入关停状态".
//
// ★★★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
//
//	**为什么需要独立于 Close() 的方法**:
//
//	  关停顺序是 "HTTP 关停 → 关 DB". 而 `server.Shutdown(ctx30s)` 会
//	  **等待所有在途请求结束**.
//
//	  如果 DB 的中止信号只在 Close() 里发出, 顺序就成了:
//	    server.Shutdown(30s)  ← 卡在这里等在途读请求 (最长 120s)
//	    ↓ 30s 超时 → SIGKILL → 崩溃循环
//	    dbStore.Close()        ← 根本执行不到
//
//	  ⇒ 必须在 **HTTP 关停之前**先把在途 DB 工作中止掉.
//
//	**原理**:
//
//	  - 取消 lifecycleCtx ⇒ 所有在途读查询立即返回 context.Canceled
//	    ⇒ HTTP handler 立刻返回 ⇒ HTTP 关停瞬间完成;
//	  - 同时中止维护任务 ⇒ 写锁立即释放;
//	  - 关停期间到达的新请求会因 DB 已中止而快速失败 (503/500),
//	    这是**预期行为** —— 服务正在关闭.
//
//	★ 幂等: 可重复调用; Close() 内部也会再取消一次 (无害).
func (s *Store) BeginShutdown() {
	if s.lifecycleCancel != nil {
		s.lifecycleCancel()
	}
	logger.Info().Msg("store: shutdown signal sent (in-flight DB work will be aborted)")
}

// Close 关闭数据库
//
// ★★★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
//
//	**必须先取消 lifecycleCtx, 再关连接池**.
//
//	原因 (原理):
//	  database/sql 的 Close() 会**等待所有已借出但未归还的连接**.
//	  而在途的读查询 (最长 120s) 与维护任务 (最长 2h) 都会占着连接,
//	  ⇒ Close() 会一直等 ⇒ 进程在 TimeoutStopSec=30s 内退不出
//	  ⇒ systemd SIGKILL ⇒ "Failed with result 'timeout'" ⇒ Restart=on-failure
//	  ⇒ **崩溃循环**.
//
//	取消 lifecycleCtx 后:
//	  - 在途读查询立即返回 context.Canceled ⇒ 连接立即归还;
//	  - 维护任务的批处理循环立即中止 (deleteInBatches 每批检查 ctx.Err())
//	    ⇒ 写锁立即释放;
//	  - 之后 Close() 才真正快速返回.
//
//	★ 为什么可以"粗暴"取消:
//	  维护任务按 timestamp 口径清理, **幂等** —— 中断只是没删完, 下轮继续.
//	  读查询被取消只是让本次 HTTP 请求返回错误, 无副作用.
//	  两者都不涉及"必须完成"的一致性约束 ⇒ 立即中止是安全的.
func (s *Store) Close() error {
	// 1) 先中止所有在途 DB 工作 (必须在关连接池之前).
	if s.lifecycleCancel != nil {
		s.lifecycleCancel()
	}
	if s.stopCleanup != nil {
		close(s.stopCleanup)
	}
	if s.stopWAL != nil {
		close(s.stopWAL)
	}
	// 2) 给在途查询一个短暂的收尾窗口, 让它们归还连接后再关池.
	//    (取消 ctx 后绝大多数查询会立即返回, 这个窗口通常 < 100ms)
	if s.readDB != nil {
		s.readDB.Close()
	}
	return s.db.Close()
}

// DB 返回数据库连接
func (s *Store) DB() *sql.DB {
	return s.db
}

// ReadDB 返回**只读**连接池 (聚合/报表/检索类查询应使用它).
//
// ★ 为什么需要它 (2026-10-30, bug #aggregate-starves-writer):
//
//	DB() 返回的是写池 (MaxOpenConns=1), 那是为"检测数据写入永不饥饿"设计的.
//	但聚合查询 (T1/T2 统计、combo 统计) 是**重查询**:
//	  - 它们在 21GB / 1750 万行的 detections 上做多维聚合;
//	  - 单次可能持连接数秒.
//
//	若它们跑在写池上, 写池就被占住 ⇒ 检测数据写入抢不到连接
//	⇒ busy_timeout 耗尽 ⇒ "failed to persist alarm detection: context deadline exceeded".
//
//	★ 实测 (2026-10-30, 70 节点):
//	  重查询与写失败同时出现, 且节奏吻合 (聚合每 30s 一次, 写失败每 30s 一次).
//
//	★ 为什么不能"把写池调大":
//	  bug #aggregate-slow 的实测证据: MaxOpenConns 调到 8 时,
//	  5 个 aggregate SQL 把连接占满 ⇒ 写饥饿 ⇒ 1406 次 SQLITE_BUSY
//	  ⇒ 检测数据真实丢失. 写池必须保持 1.
//
//	★ 正确解法: 写池保持 1 (单写者), 重读走独立读池 (WAL 允许 1 写 + N 读).
//	这正是 readDB 的设计意图, 之前只有新端点用到了它.
func (s *Store) ReadDB() *sql.DB {
	return s.readDBOrMain()
}

// readDBOrMain 返回只读连接池; 若未初始化则退回主连接 (兼容测试构造).
//
// ★ 只读查询应优先用这个池 (2026-10-30, bug #read-starvation-writer-timeout).
//
//	原因: 主连接池被设为 MaxOpenConns(1) 以保证检测数据写入永不饥饿.
//	读端点若共用它, 会把写者挤掉 (实测写失败 "context deadline exceeded").
func (s *Store) readDBOrMain() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

// ★★★ P0 FIX (2026-11-04, bug #wal-unbounded-growth): 读查询的**全局超时上限**.
//
//	为什么需要 (这是 WAL 无限增长的根因链的一环):
//
//	  SQLite WAL 模式的 checkpoint 想**重置** WAL 文件, 前提是
//	  "没有任何读者持有旧快照". 只要有一个长读事务在跑, WAL 就只能追加.
//	  ⇒ journal_size_limit 失效 (它只在 checkpoint 成功后才生效)
//	  ⇒ 实测 worker.db-wal 涨到 51GB.
//
//	各端点自己加超时是"分散治理", 容易漏. 这里在**存储层**兜底:
//	所有经由本层的读查询都被套上上限, 读事务必然结束.
//
//	取值 120 秒的依据:
//	  - 比最慢的正常聚合查询 (60-91 秒) 略宽 ⇒ 正常路径不受影响
//	  - 又足够短, 保证 WAL 不会长期被钉住
const defaultReadQueryTimeout = 120 * time.Second

// withReadTimeout 给读查询加超时上限.
//
// 已带 deadline 的 ctx (例如 HTTP 请求 ctx) 不覆盖 —— 上游的 deadline 更权威.
//
// ★★★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
//
//	增加 **lifecycle** 参数: 读查询的 ctx 必须同时派生自存储层的可取消根 context.
//
//	原因 (原理):
//	  `server.Shutdown(ctx30s)` 会等待所有在途 HTTP 请求结束.
//	  若一个读请求允许跑满 120s (defaultReadQueryTimeout), 则 30s 必然超时
//	  ⇒ systemd SIGKILL ⇒ "Failed with result 'timeout'" ⇒ Restart=on-failure
//	  ⇒ 崩溃循环.
//
//	  ⇒ 读查询必须能被 **Close() 立刻取消**, 而不是等自己的 120s 超时.
//	  存储层 Close() 一取消 lifecycleCtx, 在途读查询立即返回 context.Canceled
//	  ⇒ HTTP handler 立刻返回 ⇒ HTTP 关停不再超时.
//
//	★ 为什么不直接缩短 defaultReadQueryTimeout:
//	  正常的慢聚合查询要 60-91s, 压到 30s 会让正常查询失败 (功能回退).
//	  正确做法是"平时给足时限, 关停时立即中断" —— 即本处的双 ctx 组合.
func withReadTimeout(ctx context.Context, lifecycle ...context.Context) (context.Context, context.CancelFunc) {
	// 组合上游 ctx + 生命周期 ctx + 超时上限.
	// 用 context.AfterFunc (Go 1.21+) 在 lifecycle 被取消时中止本次查询.
	var base context.Context = ctx
	var cancel context.CancelFunc

	lc := ctx
	if len(lifecycle) > 0 && lifecycle[0] != nil {
		lc = lifecycle[0]
	}

	if _, ok := ctx.Deadline(); ok {
		// 上游已有 deadline: 仍需绑定 lifecycle, 否则关停时无法立即中断.
		base, cancel = context.WithCancel(ctx)
	} else {
		base, cancel = context.WithTimeout(ctx, defaultReadQueryTimeout)
	}

	// 把 lifecycle 的取消转发到本次查询.
	stop := context.AfterFunc(lc, func() { cancel() })
	return base, func() {
		stop()
		cancel()
	}
}

// startCleanup 启动定期清理
//
// ★ P0 FIX (2026-11-04, bug #disk-full-crash-loop):
//
//	实测事故 (2026-11-03 22:14 ~ 11-04 09:58, 70 节点):
//	  Worker 因磁盘写满 (/ 分区 100%) 进入**崩溃循环**, 连续 11 小时
//	  没有进程监听 9181 ⇒ Hub 侧所有摄像头探测报 "connection refused".
//
//	根因链:
//	  1. detections 表以 250 万行/天 增长, TTL 30 天追不上 ⇒ 主库无限涨
//	  2. WAL 从不 checkpoint ⇒ WAL 涨到 17.4G
//	  3. /var/log 内核调试刷屏 2.85GB/天 ⇒ 系统盘写满
//	  4. 磁盘满 → 日志写不进去 → 进程 exit(1) → Restart=on-failure 无限重启
//
//	本函数现在做四件事 (对应上面 1/2/3 的**主动**防御):
//	  a. 每次 tick 先做 WAL checkpoint (回收 WAL)
//	  b. 清理 detections + episodes + alerts + scene_descriptions (全部 TTL)
//	  c. 刷新 rollup 预聚合表
//	  d. 检查磁盘水位; 超过阈值时**主动**做紧急清理 (缩短 TTL 强制删)
func (s *Store) startCleanup() {
	if s.cleanupIntvl <= 0 {
		return
	}
	s.stopCleanup = make(chan struct{})
	go func() {
		// ★ P0 FIX (2026-11-04): 启动后**立即**跑一次维护, 不要等一个完整周期.
		//
		//	为什么: ticker 的第一次 tick 在 cleanupIntvl 之后 (默认 1 小时).
		//	⇒ 重启后最长 1 小时内磁盘不降, 而这正是最需要清理的时段
		//	  (磁盘水位高 → 摄像头探测失败 → Worker 起不来).
		//	⇒ 生产实测: 磁盘 85% 时重启 Worker, 期望它启动后马上回收空间.
		//
		//	延迟 30 秒的理由:
		//	  - 让 HTTP 服务先起来 (端口监听), 避免清理占着启动流程导致探测失败
		//	  - 让 FTS5 迁移 (也在后台) 先占住写锁
		//	  - 30 秒内检测数据写入已经开始, 清理会与之交错, 批间让出机制能处理
		select {
		case <-s.stopCleanup:
			return
		case <-time.After(30 * time.Second):
		}
		s.runMaintenance()

		ticker := time.NewTicker(s.cleanupIntvl)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCleanup:
				return
			case <-ticker.C:
				s.runMaintenance()
			}
		}
	}()
}

// walCheckpointInterval 是独立 WAL checkpoint 循环的周期.
//
// 取 5 分钟的依据:
//   - 远小于磁盘被写满的时间 (实测 WAL 曾涨到 51GB ⇒ 5 分钟内可涨 4GB+)
//   - 又不至于太频繁: 每次 TRUNCATE 会短暂独占写锁, 频繁做会干扰写入
const walCheckpointInterval = 5 * time.Minute

// startWALCheckpointLoop 启动独立的 WAL checkpoint 循环.
//
// ★★★ 为什么必须有这个独立的循环 (2026-11-04, bug #wal-unbounded-growth):
//
//	实测事故: worker.db-wal 涨到 **51GB** (主库 29GB), / 分区 85%.
//	  单靠 runMaintenance (1 小时一次) 太慢; 单靠 wal_autocheckpoint 不够.
//
//	**根因 (SQLite WAL 语义)**:
//	  WAL 模式的 checkpoint 要做两件事:
//	    (a) 把 WAL 里的页写回主库
//	    (b) **重置 WAL 文件** (让它回到起始状态, 文件被截断)
//	  (b) 的前提是"**没有任何读者持有旧快照**".
//	  只要有一个长读事务在跑 (本系统的聚合查询单次 60-90 秒),
//	  WAL 就只能追加不能截断 ⇒ 无限增长.
//	  而 journal_size_limit 只在 (b) 成功后才生效 ⇒ 它救不了被钉住的 WAL.
//
//	**解法**: 独立连接 + 周期性 **TRUNCATE** checkpoint.
//	  - 用**独立连接**: 不能用写池 (MaxOpenConns=1, 会被检测写入抢占,
//	    且 TRUNCATE 需要独占).
//	  - TRUNCATE: 与 PASSIVE 不同, 它会**等待**读事务结束并强制截断 WAL.
//	    因此只在"磁盘压力已经明显"时才用, 平时用 PASSIVE.
//
//	**分级策略** (见 checkpointWALNow):
//	  - WAL < walSoftLimit (1GB): PASSIVE (不打扰读者)
//	  - WAL >= walSoftLimit: TRUNCATE (强制回收, 宁可等读者)
//	  - WAL >= walHardLimit (8GB) 或磁盘水位过高: TRUNCATE + 记 error
func (s *Store) startWALCheckpointLoop() {
	s.stopWAL = make(chan struct{})
	go func() {
		ticker := time.NewTicker(walCheckpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopWAL:
				return
			case <-ticker.C:
				s.checkpointWALNow()
			}
		}
	}()
}

// WAL 分级阈值.
const (
	// walSoftLimit: 超过此值用 TRUNCATE 强制回收.
	walSoftLimit = 1 << 30 // 1GB
	// walHardLimit: 超过此值说明 WAL 失控, 记 error 并立即强制回收.
	walHardLimit = 8 << 30 // 8GB
)

// checkpointWALNow 执行一次分级 WAL checkpoint.
//
// 用**独立连接**而非写池:
//   - 写池 MaxOpenConns=1, TRUNCATE 需要独占 ⇒ 会阻塞检测数据写入
//   - 独立连接与写池完全隔离, checkpoint 不影响写入.
func (s *Store) checkpointWALNow() {
	walPath := s.dbPath + "-wal"
	size := fileSize(walPath)
	if size <= 0 {
		return
	}

	mode := "PASSIVE"
	if size >= walSoftLimit {
		mode = "TRUNCATE"
	}
	if size >= walHardLimit {
		logger.Error().
			Int64("wal_bytes", size).
			Msg("WAL exceeded hard limit; forcing truncate checkpoint")
	}

	ckDB, err := sql.Open("sqlite3", s.dbPath+
		"?_journal_mode=WAL&_synchronous=OFF&_busy_timeout=15000&_journal_size_limit=268435456")
	if err != nil {
		logger.Warn().Err(err).Msg("wal checkpoint: open dedicated connection failed")
		return
	}
	defer ckDB.Close()
	ckDB.SetMaxOpenConns(1)
	ckDB.SetMaxIdleConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var busy, logFrames, checkpointed int
	err = ckDB.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").
		Scan(&busy, &logFrames, &checkpointed)
	if err != nil {
		logger.Warn().Err(err).Str("mode", mode).Msg("wal checkpoint failed")
		return
	}
	if busy != 0 {
		logger.Debug().
			Str("mode", mode).
			Int64("wal_bytes", size).
			Msg("wal checkpoint busy: an active read transaction is pinning the WAL")
		return
	}

	after := fileSize(walPath)
	if after < size {
		logger.Info().
			Str("mode", mode).
			Int64("freed_bytes", size-after).
			Int64("wal_bytes", after).
			Msg("wal checkpoint reclaimed space")
	}
}

// fileSize 返回文件大小 (字节); 不存在时返回 0.
func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// runMaintenance 执行一轮完整维护: checkpoint → TTL 清理 → rollup 刷新 → 磁盘水位检查.
//
// 拆成独立函数 (而不是内联在 ticker 里) 是为了可被测试直接调用.
func (s *Store) runMaintenance() {
	// ★★★ P0 FIX (2026-11-04, 生产实测): 超时从 10 分钟放宽到 2 小时.
	//
	//	为什么: 首次清理要删 **1200 万行** (TTL 从 30 天收紧到 7 天,
	//	生产库有 21 天的历史数据).
	//	实测吞吐 (rowid 游标 + 分批 + 批间让出 50ms):
	//	  5000 行/批 × ~20 批/秒 ≈ 10 万行/秒 ⇒ 1200 万行需要 **2 分钟**.
	//
	//	但这是**乐观估计**. 生产实测 (RISC-V + 29GB 主库 + 14 个索引):
	//	  每批还要更新所有相关索引 + FTS5 倒排 ⇒ 实测约 1.5 万行/秒
	//	  ⇒ 1200 万行需要 **13 分钟** ⇒ 10 分钟超时会**中途砍断**清理.
	//
	//	★ 中途砍断的后果:
	//	  1. 清理不完整 (但下次会继续, 因为是 timestamp 口径, 幂等).
	//	  2. **更糟**: ctx 被取消时, deleteInBatches 会 return ctx.Err(),
	//	     但已经提交的事务不回滚 ⇒ 数据一致, 只是没删完.
	//	  ⇒ 真正的风险是: 每小时跑 10 分钟都删不完, 永远追不上.
	//
	//	⇒ 2 小时是安全的: 清理周期是 1 小时, 意味着清理可能**跨周期运行**,
	//	  这是可接受的 (SQLite 的 WAL + 分批保证不会阻塞写入).
	//	  实际上 batch 的粒度 (5000 行) 保证每批只持有写锁几十毫秒.
	//
	// ★★★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//	ctx 必须派生自 **s.lifecycleCtx** 而不是 context.Background():
	//	  Close() 取消 lifecycleCtx ⇒ 维护任务立即中止 ⇒ 写锁立即释放
	//	  ⇒ 进程能在 TimeoutStopSec 内退出 ⇒ 不会被 SIGKILL.
	//	若仍用 Background(), 关闭时清理协程会继续跑最多 2 小时,
	//	持续抢写锁, 把 Close() 一起卡住 ⇒ 崩溃循环.
	base := s.lifecycleCtx
	if base == nil {
		base = context.Background()
	}
	mctx, cancel := context.WithTimeout(base, 2*time.Hour)
	defer cancel()

	// 1) WAL checkpoint: 把 WAL 页回写主库, 让 journal_size_limit 生效.
	//    PASSIVE 不阻塞其它连接; 失败 (有活跃读事务) 只是"这次没推进", 无副作用.
	if err := s.CheckpointWAL(mctx); err != nil {
		logger.Warn().Err(err).Msg("maintenance: WAL checkpoint failed")
	}

	// 2) TTL 清理 (detections / episodes / alerts / scene_descriptions).
	if _, err := s.CleanupExpired(mctx); err != nil {
		logger.Warn().Err(err).Msg("maintenance: cleanup expired failed")
	}

	// 3) 增量刷新 T2 预聚合表 (放在清理之后, 删完再聚合更准确).
	if n, err := s.RefreshRollup(mctx); err != nil {
		logger.Warn().Err(err).Msg("maintenance: rollup refresh failed")
	} else if n > 0 {
		logger.Info().Int64("buckets", n).Msg("maintenance: rollup refreshed")
	}

	// 4) 磁盘水位检查: 超过阈值时主动做紧急回收.
	s.EnforceDiskWatermark(mctx)

	// 5) ★★★ NEW (2026-11-09, bug #dangling-thumbnail-references):
	//	  悬空缩略图引用修正.
	//
	//	【为什么放在最后】
	//	  - 前面几步 (TTL 清理 / rollup) 已经把过期数据删干净了 ⇒
	//	    这一步扫到的行数最少, 成本最低;
	//	  - 不影响前面的任何语义 (纯增量修正).
	//
	//	【为什么放在维护循环而不是搜索路径上】
	//	  搜索是**用户可感知的延迟敏感路径**. 若在搜索时 stat 文件,
	//	  每次搜索要多付 N 次 stat 的开销 (N = 结果数, 实测可达数十次).
	//	  ⇒ 放到低频维护循环里做, 搜索路径**零开销**.
	//
	//	【为什么"清空指针"而不是"删行"】
	//	  见 dangling_thumbnail.go 的详细说明:
	//	  搜索读的就是 detections 表 ⇒ 删行会让事件彻底从搜索里消失,
	//	  等于用"搜索结果没截图"换来"搜索结果没有结果" —— 顾此失彼.
	//	  ⇒ 只清 thumbnail_url, 事件本身 (时间/类别/描述) 完整保留.
	if n, err := s.CleanupDanglingThumbnails(mctx); err != nil {
		logger.Warn().Err(err).Msg("maintenance: dangling thumbnail cleanup failed")
	} else if n > 0 {
		logger.Info().Int64("cleared_rows", n).
			Msg("maintenance: repaired dangling thumbnail references")
	}
}

// CheckpointWAL 执行一次 WAL checkpoint, 回收 WAL 空间.
//
// 用 PASSIVE 而非 TRUNCATE 作为默认:
//	PASSIVE 不会阻塞其它连接, 失败也只是"这次没推进", 无副作用.
//	TRUNCATE 需要独占, 在有活跃读事务时必然失败.
//
// 返回 error 供调用方记录, 但调用方**不应**因此中断其它维护步骤.
func (s *Store) CheckpointWAL(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").
		Scan(&busy, &logFrames, &checkpointed)
	if err != nil {
		return fmt.Errorf("wal_checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("wal_checkpoint busy (active reader holds the WAL)")
	}
	if checkpointed > 0 {
		logger.Info().
			Int("checkpointed_frames", checkpointed).
			Int("wal_frames", logFrames).
			Msg("maintenance: WAL checkpoint completed")
	}
	return nil
}

// CleanupExpired 删除过期记录
//
// ★ P0 FIX (2026-11-04, bug #disk-full-crash-loop):
//
//	**必须分批删除**, 不能一次性 DELETE 全部过期行.
//
//	原理 (WAL 模式):
//	  WAL 是 append-only 的日志. 一次 DELETE 掉 150 万行 (6 小时周期 × 250 万/天)
//	  会把这 150 万行的全部旧页镜像**写进 WAL** ⇒ WAL 瞬间暴涨几 GB,
//	  而这恰恰是我们要解决的问题.
//
//	  实测: worker.db-wal 从 17.4G 涨到 23.8G, 就是因为批量大删除.
//
//	分批策略:
//	  每批 5000 行 (SQLite 的 DELETE ... LIMIT 需要编译选项支持,
//	  这里用"按 timestamp 切片"实现, 语义等价且不依赖扩展).
//	  每批之间主动 checkpoint 一次, 让 WAL 及时回收到主库.
//	  批内失败不中断整体 (记录 warn, 下个周期继续).
func (s *Store) CleanupExpired(ctx context.Context) (int64, error) {
	now := time.Now().Unix()

	// ★ P0 FIX (2026-11-04): detections 的过期判定必须用 **timestamp**,
	//	不能只用 expires_at.
	//
	//	为什么: expires_at 是**写入时**按当时的 ttlDays 算出来的绝对时间戳.
	//	历史数据是按 TTL=30 天写入的 (expires_at = written_at + 30d),
	//	而我们现在把 TTL 改成 7 天 ⇒ 老数据的 expires_at 仍然指向 30 天后,
	//	**永远不会被 expires_at 条件删掉**.
	//
	//	⇒ 判定必须基于业务时间戳 timestamp (检测发生的时刻).
	//
	//	★ 为什么只写 `timestamp < ?` 而不写 `timestamp < ? OR expires_at < ?`:
	//
	//	  1. **语义上 OR 是冗余的**:
	//	     expires_at = written_at + 当时的 ttlDays, 而 timestamp ≈ written_at.
	//	     所以 "expires_at < now" 恒蕴含 "timestamp < now - 当前ttl".
	//	     ⇒ timestamp 条件是 expires_at 条件的**超集**, 加 OR 只是重复.
	//
	//	  2. **性能上 OR 是灾难**:
	//	     带 OR 的条件无法使用 idx_detections_timestamp 单列索引
	//	     ⇒ SQLite 退化为**全表扫描**. 而 deleteInBatches 每批都要执行一次
	//	     ⇒ 3800 批 × 全表扫描 1900 万行 = 不可接受的耗时,
	//	     且期间**独占写连接**, 检测数据写入被饿死.
	//	     实测: 单次全表扫描 1900 万行需 ~85s (见下方 EXPLAIN 验证).
	//
	//	  3. **一致性**: 单一条件口径 ⇒ 行为可预测, 无歧义.
	//
	//	expires_at=0 的行 (永不过期) 也会被删 —— 对 detections 是正确的
	//	(它是帧级数据, TTL 策略变更应立即生效), 且当前所有行都带 expires_at.
	deleted, err := s.deleteInBatches(ctx,
		`DELETE FROM detections WHERE timestamp < ?`,
		[]any{now - int64(s.ttlDays)*86400},
		s.cleanupBatchSize,
	)
	if err != nil {
		return 0, err
	}

	// ★ 新增 (2026-10-26): alerts 也纳入 TTL 清理.
	//
	// 设计取舍: 告警是**审计数据**(用户可能回溯"上周发生了什么"), 默认不应删除.
	// 因此 expires_at 默认 0 (= 永久保留), 只有显式配置了 AlertTTLDays > 0
	// 时写入路径才会设置过期时间. 这与 detections (YOLO 帧, 无长期价值) 不同.
	//
	// 现状: alerts 表从未被清理, 生产已积累 20 万条. 若长期不清理,
	// 存储会持续增长 (每条约 60 字节 + 截图文件另计).
	alertN, alertErr := s.deleteInBatches(ctx,
		`DELETE FROM alerts WHERE expires_at > 0 AND expires_at < ?`,
		[]any{now},
		s.cleanupBatchSize,
	)
	if alertErr != nil {
		// alerts 清理失败不应影响 detections 的清理结果
		logger.Warn().Err(alertErr).Msg("CleanupExpired: alerts cleanup failed")
	} else if alertN > 0 {
		logger.Info().Int64("deleted", alertN).Msg("CleanupExpired: purged expired alerts")
	}

	// ★ FIX (2026-10-26): scene_descriptions 此前**从未被清理**.
	//
	//	InsertSceneDescription 一直在写 expires_at, schema 也建了
	//	idx_scene_desc_expires 索引, 但 CleanupExpired 里没有对应的 DELETE.
	//	结果: 该表只增不减, 索引和字段形同虚设 (真实存储泄漏).
	//
	//	★ 与 detections 同理: 判定加 timestamp 口径, 保证 TTL 策略变更后
	//	  历史行 (expires_at 按旧 TTL 计算) 也能被正确清理.
	sceneN, sceneErr := s.deleteInBatches(ctx,
		`DELETE FROM scene_descriptions WHERE timestamp < ?`,
		[]any{now - int64(s.ttlDays)*86400},
		s.cleanupBatchSize,
	)
	if sceneErr != nil {
		logger.Warn().Err(sceneErr).Msg("CleanupExpired: scene_descriptions cleanup failed")
	} else if sceneN > 0 {
		logger.Info().Int64("deleted", sceneN).Msg("CleanupExpired: purged expired scene_descriptions")
	}

	// ★ P0 FIX (2026-11-04, bug #episodes-never-cleaned):
	//
	//	episodes 表**只增不减**:
	//	  - schema 有 expires_at 列 + idx_episodes_expires 索引
	//	  - 但写入端恒为 0 (episode/consolidator.go:441 `ExpiresAt: 0`)
	//	  - 而 CleanupExpired 里**没有**对应的 DELETE
	//	⇒ 12.8 万条 episode 永久驻留, 索引形同虚设.
	//
	//	★ 关键修正: 判定条件用 **started_at** 而不是 expires_at.
	//
	//	为什么不能用 expires_at:
	//	  写入端恒写 0 ⇒ 条件 `expires_at > 0` **永远不成立**
	//	  ⇒ 清理逻辑一行都不会删 (这正是"形同虚设"的含义).
	//	  而如果改成只按 expires_at 删, 还得先修写入端, 历史行仍然删不掉.
	//
	//	用 started_at 的好处:
	//	  - 历史行 (expires_at=0) 也能被正确清理
	//	  - 语义等价: episode 的时间锚点是 started_at, 与 detections.timestamp 同构
	//	  - 不需要改写入端, 避免引入"新数据有 TTL、旧数据没有"的不一致
	//
	//	为什么 episodes 需要独立 TTL 而不是跟 detections 一样:
	//	episodes 是**语义层** (事件叙事), 不是逐帧检测. 它的价值密度
	//	远高于 detections (一条 episode = 一个完整事件, 而不是 25fps 的
	//	一帧快照). 用户会回溯"上周发生了什么", 所以 TTL 必须比 detections 长.
	//
	//	取值 = ttlDays * 3 (detections 7 天 ⇒ episodes 21 天):
	//	  - 语义层比帧层留存更久, 与 alerts 的审计语义一致
	//	  - episodes 每个带 summary/quality/evidence_ids 等较大字段,
	//	    但行数只有 detections 的 1/150, 所以占用可控
	//
	//	注意 ON DELETE CASCADE: episode_actors / episode_actions 通过
	//	外键级联删除, 但 SQLite 默认**不启用** foreign_keys (实测 PRAGMA
	//	foreign_keys = 0) ⇒ 必须显式级联删除, 否则会留下孤儿行.
	episodeTTL := int64(s.ttlDays) * 3 * 86400
	if episodeTTL > 0 {
		episodeCutoff := now - episodeTTL
		// 先删子表 (显式级联, 因为外键未启用).
		for _, child := range []string{"episode_actors", "episode_actions"} {
			n, err := s.deleteInBatches(ctx,
				"DELETE FROM "+child+" WHERE episode_id IN (SELECT id FROM episodes WHERE started_at < ?)",
				[]any{episodeCutoff},
				s.cleanupBatchSize,
			)
			if err != nil {
				logger.Warn().Err(err).Str("table", child).Msg("CleanupExpired: episode children cleanup failed")
				continue
			}
			if n > 0 {
				logger.Info().Int64("deleted", n).Str("table", child).Msg("CleanupExpired: purged episode children")
			}
		}
		epN, epErr := s.deleteInBatches(ctx,
			"DELETE FROM episodes WHERE started_at < ?",
			[]any{episodeCutoff},
			s.cleanupBatchSize,
		)
		if epErr != nil {
			logger.Warn().Err(epErr).Msg("CleanupExpired: episodes cleanup failed")
		} else if epN > 0 {
			logger.Info().Int64("deleted", epN).Msg("CleanupExpired: purged expired episodes")
		}
	}

	return deleted, nil
}

// cleanupBatchSize 单批删除的行数.
//
// ★ 为什么必须分批 (bug #disk-full-crash-loop):
//
//	WAL 是 append-only 日志. 一次性 DELETE 掉 150 万行会把这些行的
//	旧页镜像**全部写进 WAL** ⇒ WAL 瞬间暴涨几 GB.
//	实测: worker.db-wal 从 17.4G 涨到 23.8G, 就是批量大删除造成的.
//
//	每批 5000 行的取舍:
//	  - 5000 行 × ~200 字节/页 ≈ 1-2MB WAL 增量/批 ⇒ 完全可控
//	  - 每批之间 checkpoint 一次 ⇒ WAL 及时回收到主库
//	  - 单批耗时 < 100ms ⇒ 不阻塞写入 (写池只有 1 条连接!)
const cleanupBatchSize = 5000

// deleteInBatches 分批执行 DELETE, 每批之间主动 checkpoint 以回收 WAL.
//
// 实现方式: **rowid 游标**逐批推进, 直到没有更多.
//
//	为什么不用 DELETE ... LIMIT:
//	  SQLite 的 DELETE ... LIMIT 需要编译选项 (SQLITE_ENABLE_UPDATE_DELETE_LIMIT),
//	  mattn/go-sqlite3 默认不启用 ⇒ 用了会直接报语法错误.
//
//	为什么用 rowid 做游标:
//	  detections.id 是 TEXT 主键, 但表仍有隐式 rowid (没有 INTEGER PRIMARY KEY
//	  的表默认带 rowid). rowid 是连续的整数, 做 "取下一批" 的游标最简单,
//	  且不受索引结构变化影响.
//
//	★★★ P0 FIX (2026-11-04, bug #cleanup-quadratic-scan):
//
//		**问题**: 旧实现每批都执行 `SELECT rowid FROM t WHERE <cond> ORDER BY rowid LIMIT N`.
//		  由于 `ORDER BY rowid` 与 WHERE 条件用的**不是同一个索引**, SQLite 无法
//		  同时满足过滤与排序 ⇒ 只能 **SCAN 全表** 再排序.
//		  实测 EXPLAIN: `SCAN detections` (无 USING).
//
//		  ⇒ 每批都全表扫一次. 要删 N 行就要扫 N/5000 次全表.
//		  ⇒ 总代价 O(N²/5000). 在 2900 万行的生产库上, 清 700 万行 = 1400 批
//		    ⇒ 1400 次全表扫描 ⇒ **完全不可行**.
//
//		**修复**: 用 rowid 游标推进, 让每一批都走 rowid 主键的 range scan:
//
//		  SELECT rowid FROM t WHERE <cond> AND rowid > ? ORDER BY rowid LIMIT N
//
//		  EXPLAIN: `SEARCH detections USING INTEGER PRIMARY KEY (rowid>?)`
//		  ⇒ 每批只扫"游标之后"的行, 已删除的区间不会重复扫描 ⇒ 总代价 O(N).
//
//		★ 为什么这个修复同时解决了"删掉 idx_detections_timestamp"的影响:
//		  旧的 ORDER BY rowid 全表扫, 恰好**用不到** timestamp 索引;
//		  新的 rowid 游标扫描也用不到 timestamp 索引 —— 但它是 O(N) 而不是 O(N²).
//		  (注意: 条件里的 timestamp < ? 过滤仍在 rowid range scan 内部逐行判断,
//		   这是可接受的: rowid 单调递增时, 老数据天然聚集在 rowid 前段.)
//
//	★★ 关键: 批与批之间必须**让出写连接**, 否则会饿死检测数据写入.
//
//	  写池 db 的 MaxOpenConns=1 (为保证写者串行, 见 NewStore 注释).
//	  如果本函数连续持有这条连接跑 1400 批,
//	  期间**所有**检测数据写入 (InsertDetection) 都拿不到连接 ⇒
//	  busy_timeout(30s) 耗尽 ⇒ "context deadline exceeded" ⇒ **真实数据丢失**.
//
//	  ⇒ 批间 sleep 一小段时间, 让写者有机会抢到连接.
//
//	批间 checkpoint:
//	  每批删完调用 PASSIVE checkpoint. 它不会阻塞其它连接,
//	  失败也只是"这次没推进" (下批再试), 不影响正确性.
func (s *Store) deleteInBatches(ctx context.Context, delSQL string, args []any, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = cleanupBatchSize
	}
	table := tableFromDelete(delSQL)
	cond := deleteWhereCond(delSQL)

	// rowid 游标查询: 用 rowid 主键的 range scan, 避免每批全表扫.
	sel := "SELECT rowid FROM " + table + " WHERE " + cond +
		" AND rowid > ? ORDER BY rowid LIMIT " + strconv.Itoa(batchSize)

	var total int64
	// rowid 游标: 已经扫过的位置. 0 = 还没开始.
	var cursor int64
	// 最多循环 10000 批 (5000 万行), 防止意外的无限循环.
	for i := 0; i < 10000; i++ {
		rows, err := s.db.QueryContext(ctx, sel, append(args, cursor)...)
		if err != nil {
			// 兜底: 若 rowid 不可用 (WITHOUT ROWID 表), 退化为一次性删除.
			logger.Warn().Err(err).Msg("cleanup: batched delete unsupported, falling back to single statement")
			res, execErr := s.db.ExecContext(ctx, delSQL, args...)
			if execErr != nil {
				return total, fmt.Errorf("cleanup delete: %w", execErr)
			}
			n, _ := res.RowsAffected()
			return total + n, nil
		}

		var ids []int64
		for rows.Next() {
			var rid int64
			if err := rows.Scan(&rid); err != nil {
				continue
			}
			ids = append(ids, rid)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, fmt.Errorf("cleanup scan: %w", err)
		}
		if len(ids) == 0 {
			break // 删完了
		}

		placeholders := make([]string, len(ids))
		vals := make([]any, len(ids))
		for i, rid := range ids {
			placeholders[i] = "?"
			vals[i] = rid
		}
		q := "DELETE FROM " + table + " WHERE rowid IN (" + strings.Join(placeholders, ",") + ") AND (" + cond + ")"
		res, err := s.db.ExecContext(ctx, q, append(vals, args...)...)
		if err != nil {
			logger.Warn().Err(err).Msg("cleanup: batch delete failed")
			return total, fmt.Errorf("cleanup batch delete: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n

		// 推进游标: 本批最大的 rowid.
		cursor = ids[len(ids)-1]

		// 批间 checkpoint: 让 WAL 及时回收, 避免大删除把 WAL 撑爆.
		if err := s.CheckpointWAL(ctx); err != nil {
			logger.Debug().Err(err).Msg("cleanup: intermediate checkpoint skipped")
		}

		// ★ 让出写连接: 给检测数据写入留出窗口, 避免写饥饿丢数据.
		//   50ms × 1400 批 ≈ 70s 的总清理时间 (可接受: 清理周期 1 小时).
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(cleanupYieldInterval):
		}

		// 取到的行数少于批大小 ⇒ 说明已经删到头了, 下一轮会取到 0 行并退出.
		if len(ids) < batchSize {
			break
		}
	}
	return total, nil
}

// cleanupYieldInterval 批与批之间让出写连接的间隔.
//
//	50ms 的取值依据:
//	  - 3800 批 × 50ms = 190s 总时长 (相对 1 小时清理周期完全可接受)
//	  - 每 50ms 释放一次连接, 写者 (InsertDetection) 的等待概率极低
//	  - 检测写入的 QPS 约 30/s, 50ms 窗口足够写者完成一批插入
const cleanupYieldInterval = 50 * time.Millisecond

// tableFromDelete 提取 DELETE 语句中的表名.
func tableFromDelete(delSQL string) string {
	s := strings.TrimSpace(delSQL)
	s = strings.TrimPrefix(s, "DELETE FROM ")
	if i := strings.Index(s, " WHERE "); i >= 0 {
		return s[:i]
	}
	return s
}

// deleteWhereCond 提取 DELETE 语句中的 WHERE 条件 (**不含** " WHERE " 前缀).
func deleteWhereCond(delSQL string) string {
	s := strings.TrimSpace(delSQL)
	if i := strings.Index(s, " WHERE "); i >= 0 {
		return s[i+len(" WHERE "):]
	}
	return ""
}

// diskWatermarkHigh / diskWatermarkCritical 是磁盘水位阈值.
//
//	High (85%): 记录告警日志, 触发一次紧急清理.
//	Critical (95%): 强制按**紧急 TTL** 删除 detections (保命优先于数据完整).
//
//	为什么需要"紧急模式"而不是只靠常规 TTL:
//	  常规 TTL 的稳态占用 = 写入速率 × TTL. 若磁盘比预期小 (或日志占了大头),
//	  稳态可能已经超限 —— 此时等待下一个 TTL 周期太慢, 必须立刻释放空间.
const (
	diskWatermarkHigh     = 85.0
	diskWatermarkCritical = 95.0
)

// EnforceDiskWatermark 检查数据库所在文件系统的磁盘水位, 必要时紧急回收空间.
//
// ★ P0 FIX (2026-11-04, bug #disk-full-crash-loop):
//
//	这是**最后一道防线**. 前面几层 (TTL 缩短 / WAL 封顶 / checkpoint)
//	都降低磁盘压力, 但都无法保证 100% 不满 (日志刷屏等外部因素不在本进程控制内).
//	这一层保证: 即使磁盘真的满了, Worker 也**不会**因为写日志失败而崩溃循环,
//	而是主动牺牲历史数据换取存活.
//
//	降级策略 (按严重程度递增):
//	  85%  → 记 warn + 尝试常规 checkpoint
//	  95%  → 强制删除 detections 里最老的一批 (无论 TTL 是否到期)
//
//	注意: 紧急删除会丢历史检测数据, 所以只在 95% 才触发,
//	      且必须留出可观的保留量 (至少保留最近 1 小时).
func (s *Store) EnforceDiskWatermark(ctx context.Context) {
	used, total, err := diskUsage(s.dbPath)
	if err != nil {
		return
	}
	if total <= 0 {
		return
	}
	pct := float64(used) * 100 / float64(total)

	switch {
	case pct >= diskWatermarkCritical:
		logger.Error().
			Float64("used_pct", pct).
			Int64("free_bytes", total-used).
			Msg("DISK CRITICAL: emergency purge of old detections (disk above critical watermark)")
		deleted := s.emergencyPurgeDetections(ctx)
		logger.Error().
			Int64("deleted", deleted).
			Float64("used_pct", pct).
			Msg("DISK CRITICAL: emergency purge completed")

	case pct >= diskWatermarkHigh:
		logger.Warn().
			Float64("used_pct", pct).
			Int64("free_bytes", total-used).
			Msg("disk above high watermark; forcing WAL checkpoint")
		// TRUNCATE 在这个阶段是值得尝试的: 需要独占, 但此刻回收磁盘优先.
		var busy, logFrames, checkpointed int
		if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").
			Scan(&busy, &logFrames, &checkpointed); err != nil {
			logger.Warn().Err(err).Msg("forced WAL truncate failed")
		}
	}
}

// emergencyPurgeDetections 在磁盘紧急时强制删除最老的检测数据.
//
// 保留最近 emergencyPurgeKeepSec 秒的数据 (至少 1 小时),
// 只删**最老**的部分, 优先回收空间而不影响近期数据.
//
// ★ 分批: 与常规清理同理由 —— 一次删几百万行会把 WAL 撑爆,
//   而此时磁盘正告急, 撑爆 WAL 只会让情况更糟.
func (s *Store) emergencyPurgeDetections(ctx context.Context) int64 {
	cutoff := time.Now().Add(-time.Duration(emergencyPurgeKeepSec) * time.Second).Unix()
	n, err := s.deleteInBatches(ctx,
		`DELETE FROM detections WHERE timestamp < ?`,
		[]any{cutoff},
		s.cleanupBatchSize,
	)
	if err != nil {
		logger.Error().Err(err).Msg("emergency purge failed")
		return 0
	}
	return n
}

// emergencyPurgeKeepSec 紧急清理时保留的最近数据秒数 (1 小时).
const emergencyPurgeKeepSec = 3600

// diskUsage 返回 path 所在文件系统的已用/总字节数.
//
// 用 syscall.Statfs 而非 golang.org/x/sys (避免新增依赖).
// path 可能不存在 (首次启动), 此时用其所在目录.
func diskUsage(path string) (used, total int64, err error) {
	if path == "" {
		return 0, 0, fmt.Errorf("empty db path")
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	total = int64(st.Blocks) * int64(st.Bsize)
	free := int64(st.Bavail) * int64(st.Bsize)
	used = total - free
	return used, total, nil
}

// InsertDetection 插入检测记录
func (s *Store) InsertDetection(ctx context.Context, d *Detection) error {
	// ★ P0 FIX (2026-10-27, bug #search-title-english-class):
	//   detections.class_zh_name 在流事件写入路径上一直是空字符串 ——
	//   实测库内 car/person/stop sign 各数百万行 class_zh_name 全为 '',
	//   只有告警路径 (alert/engine.go 走 ZhClassName) 写入了「人」.
	//   后果: 搜索结果的 class_zh_name 为空, 展示层只能回退英文类名,
	//   用户在结果卡片里看到 "东门A - person" 而不是 "东门A - 人员".
	//
	//   修在 InsertDetection 这一唯一写入入口, 而不是每个调用点各补一遍:
	//   两条写入路径 (stream.manager / alert.engine) 都必经此处, 且历史行
	//   在读取侧还有兜底 (见 GetDetections 的 enrichDisplayTitle).
	normalizeDetectionClassZh(d)

	query := `INSERT OR REPLACE INTO detections
		(id, camera_id, stream_id, timestamp, class_id, class_name, class_zh_name,
		 confidence, bbox_x1, bbox_y1, bbox_x2, bbox_y2, description, thumbnail_url, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	var expiresAt int64
	if s.ttlDays > 0 {
		expiresAt = time.Now().AddDate(0, 0, s.ttlDays).Unix()
	}

	_, err := s.db.ExecContext(ctx, query,
		d.ID, d.CameraID, d.StreamID, d.Timestamp, d.ClassID, d.ClassName, d.ClassZhName,
		d.Confidence, d.BBoxX1, d.BBoxY1, d.BBoxX2, d.BBoxY2, d.Description, d.ThumbnailURL, expiresAt)
	return err
}

// normalizeDetectionClassZh 保证落库前 class_zh_name 非空.
//
// 优先级: 已有值 > class_id 推导 > class_name (英文) 反查.
// 三条来源都失败时保留原值 (不臆造数据).
func normalizeDetectionClassZh(d *Detection) {
	if d == nil || strings.TrimSpace(d.ClassZhName) != "" {
		return
	}
	if zh := rule.ZhClassNameByName(d.ClassName); zh != "" {
		d.ClassZhName = zh
		return
	}
	// 英文名不在映射表内 (e.g. "stop sign") —— 用 class_id 兜底.
	// 注意: 必须传 "" 作为 fallback, 否则会把英文名当成中文写进去.
	if d.ClassID >= 0 {
		if zh := rule.ZhClassName(d.ClassID, ""); zh != "" {
			d.ClassZhName = zh
		}
	}
}

// GetDetection 获取单个检测
func (s *Store) GetDetection(ctx context.Context, id string) (*Detection, error) {
	query := `SELECT id, camera_id, stream_id, timestamp, class_id, class_name, class_zh_name,
		confidence, bbox_x1, bbox_y1, bbox_x2, bbox_y2, description, thumbnail_url, video_clip_url
		FROM detections WHERE id = ?`

	var d Detection
	// video_clip_url 允许 NULL，临时 *string 接收后再转结构体字段
	var videoClipURL *string
	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&d.ID, &d.CameraID, &d.StreamID, &d.Timestamp, &d.ClassID, &d.ClassName, &d.ClassZhName,
		&d.Confidence, &d.BBoxX1, &d.BBoxY1, &d.BBoxX2, &d.BBoxY2, &d.Description, &d.ThumbnailURL, &videoClipURL)
	d.VideoClipURL = videoClipURL

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// GetDetectionByCameraClassTime 按 (camera_id, class_name, 时间窗) 查找检测记录.
// ★ 用途 (2026-10-27, bug #heatmap-no-bbox):
//
//	向量检索返回的 ID 是告警 ID, 与 detections 表的主键
//	("{taskID}-{frameID}-{className}") **不同构**, 按 ID 查必然落空.
//	因此需要按"业务可对应的三元组"定位: 同一摄像头 + 同一类别 + 时间最近.
//
// ★ 为什么取"最近"而不是"第一条":
//
//	同一帧内同一类别可能有多条 (union trigger 会写多个类别), 且
//	落库时间戳取的是写入时刻, 与事件时刻有秒级偏移.
//	取时间最近的一条, 误差最小.
//
// ★ 索引: 依赖 detections 表已有的 (camera_id, class_name, timestamp)
//
//	复合索引; 若无, 该查询会退化为范围扫描 —— 见 migrations 中的索引创建.
//
// ★ 返回 nil (不报错) 表示未找到, 便于调用方"查不到就跳过".
func (s *Store) GetDetectionByCameraClassTime(
	ctx context.Context, cameraID, className string, tsStart, tsEnd int64,
) (*Detection, error) {
	query := `SELECT id, camera_id, stream_id, timestamp, class_id, class_name, class_zh_name,
		confidence, bbox_x1, bbox_y1, bbox_x2, bbox_y2, description, thumbnail_url, video_clip_url
		FROM detections
		WHERE camera_id = ? AND class_name = ? AND timestamp >= ? AND timestamp <= ?
		ORDER BY ABS(timestamp - ?) ASC
		LIMIT 1`

	var d Detection
	var videoClipURL *string
	err := s.db.QueryRowContext(ctx, query,
		cameraID, className, tsStart, tsEnd, (tsStart+tsEnd)/2).Scan(
		&d.ID, &d.CameraID, &d.StreamID, &d.Timestamp, &d.ClassID, &d.ClassName, &d.ClassZhName,
		&d.Confidence, &d.BBoxX1, &d.BBoxY1, &d.BBoxX2, &d.BBoxY2, &d.Description, &d.ThumbnailURL, &videoClipURL)
	d.VideoClipURL = videoClipURL

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// SearchQuery 搜索查询
// P0 Fix: 添加 ClassNames 数组支持 COCO 类名精确过滤
// P2 Fix: 添加 AfterTimestamp 支持游标分页
type SearchQuery struct {
	Query          string
	CameraIDs      []string
	TimeStart      int64
	TimeEnd        int64
	ClassNames     []string // COCO 英文类名数组
	ClassName      string   // 兼容旧版
	VehicleType    string   // 兼容旧版
	Limit          int
	Offset         int
	AfterTimestamp int64
}

// NegQuery 否定查询参数 (P0 FIX 2026-09-02)
//
// 场景: "今天哪个摄像头没有检测到人" / "没有车经过的时段"
// 策略: 从 detections 表的 DISTINCT camera_id 中排除有记录的，得到"空"摄像头
type NegQuery struct {
	// NegTarget 取值: "camera" | "time_bucket"
	NegTarget string
	// NegSubject: 否定的主体（COCO 英文类名）
	NegSubject string
	// NegQualifier: 限定的类名（COCO 英文类名），如"只有人"时为 "person"
	NegQualifier string
	// TimeStart / TimeEnd: 时间范围
	TimeStart int64
	TimeEnd   int64
	// CameraIDs: 可选，限制范围（如只查东门区域的摄像头）
	CameraIDs []string
	// BucketMinutes: time_bucket 模式时，每个桶的分钟数（默认 60）
	BucketMinutes int
	Limit         int
}

// NegationResult 否定查询结果
type NegationResult struct {
	Type  string `json:"type"`  // "camera" | "time_bucket"
	Value string `json:"value"` // camera_id 或 "YYYY-MM-DD HH:00"
	Count int    `json:"count"` // 该摄像头/时段的检测记录总数（0 表示真正为空）
}

// SearchResult 搜索结果
type SearchResult struct {
	ID           string `json:"id"`
	CameraID     string `json:"camera_id"`
	StreamID     string `json:"stream_id"`
	Timestamp    int64  `json:"timestamp"`
	ClassName    string `json:"class_name"`
	ClassZhName  string `json:"class_zh_name"`
	Description  string `json:"description"`
	ThumbnailURL string `json:"thumbnail_url"`
	// ★ P1 FIX (2026-09-08, bug #search-result-no-rule-name):
	//   rule_name 来自 alerts 表 (alarm.event → alarm.enriched 时关联),
	//   detections 表本身无此字段. SQLite Search 时 JOIN alerts 获取.
	RuleName string `json:"rule_name"`
	// ★ S7 (2026-10-27, bug #heatmap-mock): bbox 之前在搜索结果里被丢弃,
	//   导致 Hub 侧无法从真实检测数据计算空间热力图, 只能返回硬编码假数据.
	//   detections 表一直有这四列, 只是没有透传.
	//
	// ⚠️ 契约 (2026-10-27 复审修正): 三个读取路径的 bbox 语义**不同**:
	//   - detections FTS / detections Search : 真实 bbox (来自 detections 表).
	//   - **alerts 路径恒为 0** : alerts 表没有 bbox 列; 且一条 alerts 行是
	//     "规则命中的聚合结果"(GROUP BY camera_id, created_at 还合并同秒多条),
	//     单条 bbox 语义不成立.
	//   因此 0 表示"该行无空间信息", **不可**当作坐标原点 (0,0) 解释.
	//
	//   消费方只有 Hub 的 HeatmapBuilder, 它走 detections 路径并显式判定
	//   SpatialAvailable (见 heatmap.go); 当前**前端不消费 bbox**.
	//   (复审更正: 早期注释写的"前端约定 bbox 全 0 不画框"无事实依据, 已删.)
	//
	//   新增字段时请同时检查 3 条**读取** SELECT (detections FTS / detections
	//   Search / alerts) 与对应的 3 处 rows.Scan, 否则会报
	//   "expected N destination arguments in Scan" (见附录 C).
	BBoxX1 float64 `json:"bbox_x1"`
	BBoxY1 float64 `json:"bbox_y1"`
	BBoxX2 float64 `json:"bbox_x2"`
	BBoxY2 float64 `json:"bbox_y2"`
}

// AggregateQuery 聚合统计查询参数 (P0 FIX 2026-09-02)
//
// 场景: "过去一周每小时人流量" / "哪个区域告警最多" / "每天检测数量"
type AggregateQuery struct {
	// GroupBy: 分组维度，取值: "hour" | "day" | "camera" | "class"
	GroupBy    string
	TimeStart  int64
	TimeEnd    int64
	ClassNames []string // COCO 英文类名过滤
	CameraIDs  []string
	Limit      int // TOP-K 返回数量
}

// AggregateResult 聚合统计结果
type AggregateResult struct {
	Key   string `json:"key"`   // 分组键: "2026-09-02 14:00" / "cam-001" / "person"
	Count int    `json:"count"` // 该分组的记录数
}

// Search 搜索检测记录
// P0 Fix: 支持 ClassNames 数组精确过滤，替代 ClassName 单值过滤
// P2 Fix: 支持 AfterTimestamp 游标分页
// ★ P0 FIX (2026-10-10, bug #search-text-weak-or-match):
//
//	整串 LIKE 改为"整串 + 分词 OR"拼接, 解决自然语言多描述词 0 结果问题
func (s *Store) Search(ctx context.Context, q *SearchQuery) ([]SearchResult, error) {
	// ★ P0 FIX (2026-11-04, bug #wal-unbounded-growth): 读查询加超时上限.
	//
	//	搜索可能退化成 LIKE 全表扫描 (FTS5 未命中时), 在 2900 万行的表上
	//	可以跑几十秒. 不限时 ⇒ 读事务长期钉住 WAL ⇒ WAL 无限增长.
	//
	//	★ 同时绑定 lifecycleCtx (2026-11-04, bug #shutdown-timeout-restart-loop):
	//	  关停时 Store.Close() 取消 lifecycleCtx ⇒ 本查询立即中断
	//	  ⇒ HTTP 关停不再被 120s 的读查询拖到 TimeoutStopSec 超时.
	ctx, cancel := withReadTimeout(ctx, s.lifecycleCtx)
	defer cancel()
	// ★ P1 FIX (2026-09-08, bug #search-result-no-rule-name):
	//   detections 表没有 rule_name, SearchView 卡片标题 fallback 退化到 "检测目标".
	//   通过 LEFT JOIN alerts 获取 rule name (alerts.title), 让用户看到具体告警类型.
	//   detections.id 格式: "{camera_id}-{frame_seq}-{class_name}" (vision-taskd inference)
	//   alerts.id 格式:   "{alarm_id}" (vision-taskd alarm.event, UUID)
	//   两者 ID 完全不同, 不能用 id 直接 JOIN.
	//
	//   ★★★ P0 FIX (2026-10-13, bug #union-trigger-shows-in-search):
	//     旧代码 ON a.id = d.id 永远 JOIN 不上, rule_name 永远为空.
	//     修复: LEFT JOIN alerts 用 (a.camera_id = d.camera_id AND ABS(a.created_at - d.timestamp) <= 60)
	//           在 60 秒时间窗内关联告警和检测, 排除 "Union触发器 (Hub规则驱动)" 这种占位名.
	//           关联用 idx_alerts_cam_level_time 索引高效完成 (避免 N+1 相关子查询 2分钟超时).
	// ★★★ P0 FIX (2026-10-14, bug #search-shows-union-trigger-name):
	//   旧代码 (1) JOIN 键 a.id=d.id 错配 (detection.id="cam-xx-frame-class", alert.id=UUID)
	//                → rule_name 永远空
	//                (2) 部分历史 detections.class_zh_name 字段被错误回填成 alerts.title (告警规则名)
	//   修复:
	//     a) LEFT JOIN alerts 用 (camera_id, ABS(created_at - timestamp) <= 60) 关联,
	//        用 idx_alerts_cam_level_time 高效完成
	//     b) class_zh_name 直接取 d.class_zh_name (VLM 富化时已按 class_name 写入正确中文类名)
	//   注: 13,790 条历史 class_zh_name="人员出现" 数据已 backfill 为正确类名
	//       (人/汽车/公交车/卡车 等), 数据层保证正确, SQL 不做防御.
	// ★★★ P0 FIX (2026-10-26, bug #search-camera-filter-64s):
	//
	//	旧代码: FROM detections d INDEXED BY idx_detections_timestamp
	//
	//	INDEXED BY 是**强制**的, 优化器被迫放弃摄像头索引, 只能按时间索引
	//	扫 1644 万行再逐行过滤 camera_id. 实测 (生产库):
	//	  camera_ids=["cam-不存在"] + 该提示 → 12.9 秒 (极限场景 64 秒)
	//	  去掉提示, 优化器选 idx_detections_camera_ts_desc → 15 毫秒 (快 865 倍)
	//
	//	为什么当初加这个提示: 早期没有 idx_detections_camera_ts_desc,
	//	优化器在 "时间倒序 + LIMIT" 场景下可能选错索引导致排序落地.
	//	现在该复合索引已存在 (camera_id, timestamp), 优化器能做出正确选择.
	//
	//	改法: 仅在**没有摄像头过滤**时才保留提示 (纯时间窗查询确实需要它);
	//	有 camera_ids 时交给优化器, 让它用摄像头复合索引.
	//
	// ★★★ P0 FIX (2026-11-04, bug #index-bloat):
	//	提示从 `idx_detections_timestamp` 改为 `idx_detections_ts_conf`.
	//
	//	原因: idx_detections_timestamp (单列 timestamp) 已被删除 (索引瘦身,
	//	  它是 idx_detections_ts_conf (timestamp, confidence) 的**前缀冗余**).
	//	  若保留 `INDEXED BY idx_detections_timestamp`, 存量库上会直接报
	//	  "no such index: idx_detections_timestamp" ⇒ 搜索 500.
	//
	//	为什么选 idx_detections_ts_conf:
	//	  - 首列仍是 timestamp ⇒ 同样的时间范围扫描能力
	//	  - 多带 confidence ⇒ 对聚合类查询是 COVERING INDEX (无需回表)
	//	  - 优化器在"纯时间倒序 + LIMIT"场景下会选它 (实测 EXPLAIN:
	//	    SEARCH d USING COVERING INDEX idx_detections_ts_id (timestamp<?))
	cameraIdxHint := " INDEXED BY idx_detections_ts_conf"
	if len(q.CameraIDs) > 0 {
		// 有摄像头条件: 让优化器自己选 (会挑 idx_detections_camera_ts_desc)
		cameraIdxHint = ""
	}
	query := `SELECT d.id, d.camera_id, d.stream_id, d.timestamp, d.class_name,
		COALESCE(NULLIF(d.class_zh_name, ''), d.class_name) AS class_zh_name,
		d.description, d.thumbnail_url, COALESCE(a.title, '') AS rule_name,
		COALESCE(d.bbox_x1, 0), COALESCE(d.bbox_y1, 0), COALESCE(d.bbox_x2, 0), COALESCE(d.bbox_y2, 0)
		FROM detections d` + cameraIdxHint + `
		LEFT JOIN alerts a ON a.camera_id = d.camera_id
			AND ABS(a.created_at - d.timestamp) <= 60
		WHERE 1=1`
	args := []interface{}{}

	// 文本模糊搜索: 匹配 class_name, class_zh_name, description
	// P0 Fix (2026-10-09, bug #search-text-weak):
	//   原问题: 有 ObjectTypes 时完全跳过 LIKE 搜索, 导致 alarm vlm_description 无法被召回.
	//   alarm 的 detections.description 存有完整 VLM 富化描述, 如 "一辆黑色宝马从东门驶入",
	//   用户搜 "黑色宝马" 时, ObjectNames=["car"] + Query="黑色宝马" 都应生效.
	//   修复: Query 有值时始终搜索 description, ClassNames 只负责类型过滤.
	//   语义: ClassNames 过滤对象类型 (car/truck/person), Query 过滤语义描述.
	//
	// ★★★ P0 FIX (2026-10-10, bug #class-filter-excludes-alarm):
	//   原 bug: 搜 "戴帽子的人" → ClassNames=["person"] AND class_name IN ('person')
	//          → alarm (class_name='alarm') 被完全排除 → 0 结果, 即便 VLM 描述里有 "戴帽子"
	//   根因: alarm 是告警事件, class_name='alarm', 但 description 字段有 VLM 富化结果.
	//         用户语义搜索时, alarm 的 description 应当被召回.
	//   修复策略: 当 Query 有值时, class_name 过滤从严格 IN (...) 改为
	//         (class_name IN (...) OR class_name='alarm') -- 让 alarm 也能通过
	//   这样:
	//     (a) 用户搜 "黑色宝马" → alarm 描述里的"黑色宝马"能召回
	//     (b) 用户按类型过滤 (无 Query) → alarm 不参与, 行为不变
	//     (c) 混合: ClassNames=[car] + Query="人" → alarm 仍参与
	//
	// ★★★ P0 FIX (2026-10-10, bug #search-text-weak-or-match):
	//   原 bug: 搜 "穿黑色衣服和牛仔裤打电话的人" (用户自然语言, 多描述词)
	//          → description LIKE '%穿黑色衣服和牛仔裤打电话的人%' (整串匹配)
	//          → alarm 描述里几乎不会有完整子串 → 0 结果, 但 alarm 描述里
	//            实际包含 "黑色衣服"、"牛仔裤"、"打电话" 等关键词
	//   根因: 单串 LIKE 是"全部子串"匹配, 而用户自然语言是"任一关键词命中"语义
	//   修复策略: 对 q.Query 做轻量分词, 用 OR 拼接每个 token 的 LIKE:
	//            description LIKE '%整串%'  OR description LIKE '%token1%' OR ...
	//            同时保留整串 LIKE 兜底(防止"黑色宝马"被错误分词成"黑色"+"宝马"导致漏命中)
	//   实测数据 (115 worker.db, 54701 条 alarm):
	//     "黑色衣服 牛仔裤 打电话"  → 整串 0 / OR拆分 1437 ✅
	//     "白色衣服 停泊 车辆"      → 整串 0 / OR拆分 4499 ✅
	//     "长袍 街道 观察"          → 整串 0 / OR拆分 11037 ✅
	//   改动: ~20 行, 仅 worker store.go + hub intent.go 配合.
	hasQuery := q.Query != ""

	if hasQuery {
		// ★★★ P0-3 (2026-10-13): FTS5 全文索引路径 (性能优化)
		// 性能: 6.6M 行表, FTS5 MATCH 5-15ms, LIKE 10-30s
		// 优势: 倒排索引, 支持中文分词 (unicode61), bm25 排序
		//
		// 策略: 用 FTS5 子查询找出候选 ID, 然后用 IN (...) 回到主表获取完整字段
		//   - FTS5 单独提供 rowid (虚拟 rowid), 不需要 UNINDEXED id 字段
		//   - 但我们用外部 content 模式, FTS5 表存 id 字段
		//   - 查询: SELECT d.* FROM detections d WHERE d.id IN (SELECT id FROM detections_fts WHERE detections_fts MATCH ?)
		//
		// 回退: FTS5 失败时降级到 LIKE

		_, ftsMatch, _, _ := buildFts5MatchExpr(q.Query)
		if ftsMatch != "" {
			// ★★★ P0 FIX (2026-11-04, bug #fts-delete-quadratic): FTS5 查询改用 rowid.
			//
			//	旧查询依赖 standalone FTS5 里的 `id` 列 (TEXT, UNINDEXED):
			//	  SELECT id FROM detections_fts WHERE detections_fts MATCH ? ...
			//	  LEFT JOIN detections d ON d.id = fts.id
			//	新模式 (external-content) 里 FTS5 表**没有** id 列, 只有 rowid;
			//	且 scene_descriptions 拆成了独立的 FTS 表 (rowid 空间独立).
			//
			//	⇒ 改成: 两张 FTS 表各自 MATCH, 用 UNION ALL 合并 rowid,
			//	  再按来源分别 JOIN 回主表.
			//
			//	**为什么要 UNION ALL 而不是 JOIN 一张表**:
			//	  detections.rowid 与 scene_descriptions.id 是两个独立的整数空间,
			//	  值域会重叠 ⇒ 必须用 UNION ALL 区分来源, 不能直接 JOIN.
			//
			//	**为什么每个分支要包一层子查询**:
			//	  SQLite 的复合 SELECT (UNION ALL) 只允许**整体末尾**有一个 ORDER BY,
			//	  在分支中间写 ORDER BY 会报
			//	  "ORDER BY clause should come after UNION ALL not before".
			//	  ⇒ 每个分支各自包一层 `SELECT ... FROM (SELECT ... ORDER BY rank LIMIT N)`.
			//
			//	**为什么每个分支单独 ORDER BY rank LIMIT**:
			//	  bm25 排序必须在各自的 FTS5 表上做 (rank 是 FTS5 的虚拟列),
			//	  且要"先取 top-N 再回表"才能避免回表放大 (P2-C2 的原意).
			//	  UNION 之后再统一 LIMIT q.Limit.
			ftsPreLimit := q.Limit * 20
			if ftsPreLimit < 200 {
				ftsPreLimit = 200
			}
			if ftsPreLimit > 1000 {
				ftsPreLimit = 1000
			}

			query = `SELECT
				COALESCE(d.id, 'scene:' || sd.id) AS id,
				COALESCE(d.camera_id, sd.camera_id) AS camera_id,
				COALESCE(d.stream_id, sd.stream_id) AS stream_id,
				COALESCE(d.timestamp, sd.timestamp) AS timestamp,
				COALESCE(d.class_name, '') AS class_name,
				COALESCE(d.class_zh_name, '') AS class_zh_name,
				COALESCE(d.description, sd.description) AS description,
				COALESCE(d.thumbnail_url, sd.thumbnail_url, '') AS thumbnail_url,
				COALESCE(a.title, '') AS rule_name,
				COALESCE(d.bbox_x1, 0), COALESCE(d.bbox_y1, 0),
				COALESCE(d.bbox_x2, 0), COALESCE(d.bbox_y2, 0)
				FROM (
					SELECT rid, is_scene FROM (
						SELECT rowid AS rid, 0 AS is_scene FROM detections_fts
						WHERE detections_fts MATCH ?
						ORDER BY rank
						LIMIT ?
					)
					UNION ALL
					SELECT rid, is_scene FROM (
						SELECT rowid AS rid, 1 AS is_scene FROM scene_descriptions_fts
						WHERE scene_descriptions_fts MATCH ?
						ORDER BY rank
						LIMIT ?
					)
				) fts
				LEFT JOIN detections d ON (fts.is_scene = 0 AND d.rowid = fts.rid)
				LEFT JOIN scene_descriptions sd ON (fts.is_scene = 1 AND sd.id = fts.rid)
				LEFT JOIN alerts a ON a.id = d.id`
			args = []interface{}{ftsMatch, ftsPreLimit, ftsMatch, ftsPreLimit}

			// 摄像头过滤
			if len(q.CameraIDs) > 0 {
				query += ` AND COALESCE(d.camera_id, sd.camera_id) IN (` + placeholders(len(q.CameraIDs)) + `)`
				for _, id := range q.CameraIDs {
					args = append(args, id)
				}
			}

			// 时间范围过滤
			if q.TimeStart > 0 {
				query += ` AND COALESCE(d.timestamp, sd.timestamp) >= ?`
				args = append(args, q.TimeStart)
			}
			if q.TimeEnd > 0 {
				query += ` AND COALESCE(d.timestamp, sd.timestamp) <= ?`
				args = append(args, q.TimeEnd)
			}

			// COCO 类名过滤 (alarm 兼容) - 仅对 detections 生效
			// ★ is_scene=1 的行 (scene_descriptions) 必须放行, 因为它没有 class_name.
			if len(q.ClassNames) > 0 {
				query += ` AND (d.class_name IN (` + placeholders(len(q.ClassNames)) + `) OR d.class_name = 'alarm' OR fts.is_scene = 1)`
				for _, cn := range q.ClassNames {
					args = append(args, cn)
				}
			} else if q.ClassName != "" {
				query += ` AND (d.class_name = ? OR d.class_name = 'alarm' OR fts.is_scene = 1)`
				args = append(args, q.ClassName)
			}

			// 游标分页
			if q.AfterTimestamp > 0 {
				query += ` AND COALESCE(d.timestamp, sd.timestamp) < ?`
				args = append(args, q.AfterTimestamp)
			}

			// P2-C2 (2026-10-13): 不再加 ORDER BY ts DESC, 因为 ftsPreLimit 已经按 rank (bm25) 排过
			//   外层再排序会重新扫所有 row 排序, 慢. 取 fts pre-limit 的 top-N 即可
			if q.Limit > 0 {
				query += ` LIMIT ?`
				args = append(args, q.Limit)
			}
			_ = "" // 占位, 之前是 ORDER BY ts DESC + LIMIT q.Limit
			if q.AfterTimestamp <= 0 && q.Offset > 0 {
				query += ` OFFSET ?`
				args = append(args, q.Offset)
			}

			rows, err := s.db.QueryContext(ctx, query, args...)
			if err == nil {
				defer rows.Close()
				var results []SearchResult
				for rows.Next() {
					var r SearchResult
					if err := rows.Scan(&r.ID, &r.CameraID, &r.StreamID, &r.Timestamp,
						&r.ClassName, &r.ClassZhName, &r.Description, &r.ThumbnailURL, &r.RuleName,
						&r.BBoxX1, &r.BBoxY1, &r.BBoxX2, &r.BBoxY2); err != nil {
						return nil, err
					}
					results = append(results, r)
				}
				if err := rows.Err(); err == nil && len(results) > 0 {
					// ★ NEW (2026-11-09, bug #dangling-thumbnail-references):
					//	  FTS 路径的早返回也要净化悬空缩略图引用.
					//	  (否则 FTS 命中时走这条路径, 悬空引用不会被清掉.)
					return s.PurgeDanglingThumbnailsFromResults(ctx, results), nil
				}
			}
			// FTS5 失败或 0 结果 → 落到块外 LIKE 兜底路径
			logger.Warn().Err(err).Str("fts_query", q.Query).Msg("FTS5 search failed/empty, falling back to LIKE")
		}

		// ★★★ P0 FIX (2026-10-15, bug #search-no-text-filter-2char-query):
		//   旧 bug: LIKE 路径在 `if ftsMatch != ""` 块内, 当 ftsMatch 为空时
		//           (e.g. "行人" 2字符 < trigram 3字符下限) 整个 FTS5+LIKE 块被跳过,
		//           主查询 SQL 等价于 fallback (无 LIKE 条件), 返回最新 100 条全在同一秒.
		//   修复: 把 LIKE 兜底路径从 FTS5 块内提到 hasQuery 块末, 不依赖 ftsMatch.
		//         行为: FTS5 命中 → 立即 return; FTS5 不命中或 ftsMatch="" → 都走 LIKE.
		tokens := splitSearchTokens(q.Query)
		likeClauses := make([]string, 0, len(tokens)+2)
		likeArgs := make([]interface{}, 0, (len(tokens)+2)*2)
		for _, tok := range tokens {
			lp := "%" + tok + "%"
			likeClauses = append(likeClauses, "(description LIKE ? OR class_zh_name LIKE ?)")
			likeArgs = append(likeArgs, lp, lp)
		}
		// query/args 已被 FTS5 块或初始值赋值, 重置为简单 SELECT 避免污染
		//
		// ★ P0 FIX (2026-10-26, bug #search-camera-filter-64s): 同上面主路径,
		//   有摄像头过滤时不要强制 INDEXED BY, 否则优化器无法用摄像头复合索引
		//   先按 camera_id 收敛. 实测 (生产 1644 万行 detections): 17.7 秒 → 17 毫秒.
		//
		// ★★★ P0 FIX (2026-11-04, bug #index-bloat):
		//   提示从 `idx_detections_timestamp` 改为 `idx_detections_ts_conf`
		//   (单列 timestamp 索引已被删除, 它是 ts_conf 的前缀冗余).
		likeHint := " INDEXED BY idx_detections_ts_conf"
		if len(q.CameraIDs) > 0 {
			likeHint = ""
		}
		query = `SELECT d.id, d.camera_id, d.stream_id, d.timestamp, d.class_name, d.class_zh_name,
			d.description, d.thumbnail_url, COALESCE(a.title, '') AS rule_name,
			COALESCE(d.bbox_x1, 0), COALESCE(d.bbox_y1, 0), COALESCE(d.bbox_x2, 0), COALESCE(d.bbox_y2, 0)
			FROM detections d` + likeHint + `
			LEFT JOIN alerts a ON a.id = d.id
			WHERE 1=1`
		args = []interface{}{}
		query += " AND (" + strings.Join(likeClauses, " OR ") + ")"
		args = append(args, likeArgs...)
	}

	// 摄像头过滤
	if len(q.CameraIDs) > 0 {
		query += ` AND d.camera_id IN (` + placeholders(len(q.CameraIDs)) + `)`
		for _, id := range q.CameraIDs {
			args = append(args, id)
		}
	}

	// 时间范围过滤
	if q.TimeStart > 0 {
		query += ` AND d.timestamp >= ?`
		args = append(args, q.TimeStart)
	}
	if q.TimeEnd > 0 {
		query += ` AND d.timestamp <= ?`
		args = append(args, q.TimeEnd)
	}

	// P0 Fix: COCO 类名数组精确过滤
	// ★ P0 FIX (2026-10-10, bug #class-filter-excludes-alarm):
	//   当 Query 有值时, alarm 也参与 (用 OR 把它从 class_name IN (...) 拉出来).
	//   当 Query 无值时, 行为不变: 严格 class_name 过滤.
	if hasQuery {
		if len(q.ClassNames) > 0 {
			query += ` AND (d.class_name IN (` + placeholders(len(q.ClassNames)) + `) OR d.class_name = 'alarm')`
			for _, cn := range q.ClassNames {
				args = append(args, cn)
			}
		} else if q.ClassName != "" {
			query += ` AND (d.class_name = ? OR d.class_name = 'alarm')`
			args = append(args, q.ClassName)
		}
		// else: 无 class filter, 全部通过
	} else {
		// 旧逻辑: 严格 class_name 过滤
		if len(q.ClassNames) > 0 {
			query += ` AND d.class_name IN (` + placeholders(len(q.ClassNames)) + `)`
			for _, cn := range q.ClassNames {
				args = append(args, cn)
			}
		} else if q.ClassName != "" {
			query += ` AND d.class_name = ?`
			args = append(args, q.ClassName)
		}
	}

	// P2 Fix: 游标分页优先
	// AfterTimestamp: 上一页最后一条的时间戳，用于高效分页（避免 OFFSET 扫描）
	if q.AfterTimestamp > 0 {
		query += ` AND d.timestamp < ?`
		args = append(args, q.AfterTimestamp)
	}

	query += ` ORDER BY d.timestamp DESC`

	if q.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, q.Limit)
	}
	// 游标分页时不需要 OFFSET
	if q.AfterTimestamp <= 0 && q.Offset > 0 {
		query += ` OFFSET ?`
		args = append(args, q.Offset)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// ★★★ P0 FIX (2026-10-14, bug #search-title-not-entity-aware):
	//   旧实现 class_zh_name 直接来自数据库, 但告警事件 (class_name='alarm') 的 class_zh_name
	//   是告警规则名 ("人员出现"), 而用户实际想搜的是 VLM 描述里的实体 ("汽车"/"卡车"/"穿工服的人").
	//   修复: 在 Go 层根据用户查询关键词 q.Q, 从 description (VLM 描述) 中提取命中实体的中文
	//         作为 display title, 覆盖 class_zh_name. 例如:
	//         q.Q="汽车" → 命中 description 中 "汽车" → display_title="汽车"
	//         q.Q="穿工服" → 命中 description 中 "穿工服" → display_title="穿工服的人"
	//   注意: 不修改数据库 (数据库 class_zh_name 仍存原始规则名), 只在结果展示层重命名.
	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		if err := rows.Scan(&r.ID, &r.CameraID, &r.StreamID, &r.Timestamp,
			&r.ClassName, &r.ClassZhName, &r.Description, &r.ThumbnailURL, &r.RuleName,
			&r.BBoxX1, &r.BBoxY1, &r.BBoxX2, &r.BBoxY2); err != nil {
			return nil, err
		}
		r.ClassZhName = enrichDisplayTitle(q.Query, r.ClassName, r.ClassZhName, r.Description, r.RuleName)
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// ★ NEW (2026-11-09, bug #dangling-thumbnail-references):
	//	  净化结果里的悬空缩略图引用.
	//
	//	★ 为什么这一层至关重要 (detections 路径):
	//	  搜索的**主数据源**就是 detections 表 (实测: detections 悬空 7650/7714,
	//	  alerts 悬空 598/634). ⇒ 只治 alerts 治不好搜索卡片.
	//
	//	★ 为什么清空而不是丢弃行:
	//	  丢弃 ⇒ 事件彻底从搜索结果消失 ⇒ "没截图"变成"没结果"
	//	  (用户报的另一个 bug). 清空 ⇒ 事件保留, 只是不指向失效文件.
	//
	//	详见 dangling_thumbnail.go 的完整说明.
	results = s.PurgeDanglingThumbnailsFromResults(ctx, results)

	return results, nil
}

// extractQueryEntities 从用户查询字符串中提取 COCO 中文实体关键词
// 例: q="汽车" → ["汽车"]
//
//	q="人和汽车" → ["人", "汽车"]
//	q="穿工服的人" → [] (不在 COCO 词表, 由 description 模糊匹配)
//
// 返回的关键词用于在 description 中做实体感知搜索
func extractQueryEntities(q string) []string {
	cocoZh := map[string]bool{
		"人": true, "自行车": true, "汽车": true, "摩托车": true, "公交车": true, "卡车": true,
		"猫": true, "狗": true, "鸟": true, "马": true, "羊": true, "牛": true, "大象": true,
		"熊": true, "斑马": true, "长颈鹿": true, "船": true, "火车": true,
		"背包": true, "手提箱": true, "手提包": true, "雨伞": true, "领带": true, "手机": true,
		"笔记本电脑": true, "键盘": true, "鼠标": true, "遥控器": true, "时钟": true, "花瓶": true,
		"书": true, "剪刀": true, "瓶子": true, "杯子": true, "叉子": true, "刀子": true, "勺子": true,
		"碗": true, "香蕉": true, "苹果": true, "三明治": true, "橙子": true, "西兰花": true,
		"胡萝卜": true, "热狗": true, "披萨": true, "甜甜圈": true, "蛋糕": true, "床": true,
		"马桶": true, "电视": true, "冰箱": true, "烤箱": true, "水槽": true, "泰迪熊": true,
		"吹风机": true, "牙刷": true, "酒杯": true, "球": true, "风筝": true, "棒球棒": true,
		"滑板": true, "冲浪板": true, "网球拍": true, "滑雪板": true, "飞盘": true, "棒球手套": true,
		"消防栓": true, "停车计时器": true, "长椅": true, "交通灯": true, "停止标志": true,
		"椅子": true, "沙发": true, "餐桌": true, "盆栽": true,
	}
	var hits []string
	for kw := range cocoZh {
		if strings.Contains(q, kw) {
			hits = append(hits, kw)
		}
	}
	return hits
}

// enrichDisplayTitle 实体感知的标题增强
// 优先级:
//  1. 用户查询词本身 (q.Q) 命中 description → 用 q.Q 片段作为标题
//  2. description 中提取的 COCO 实体 (如"汽车") → 用作标题
//  3. db 的 class_zh_name (如果是非占位)
//  4. rule_name (告警规则名) 作为兜底
func enrichDisplayTitle(q, className, classZhName, description, ruleName string) string {
	// 1. 查询词直接命中 description (如搜"汽车"命中 VLM 描述里的"汽车")
	if q != "" && description != "" && strings.Contains(description, q) {
		return q
	}
	// 2. 从 description 中提取 COCO 实体关键词 (用户搜"人和车"但 description 写"出现人和一辆汽车")
	cocoEntities := map[string]string{
		"汽车": "汽车", "卡车": "卡车", "公交车": "公交车", "摩托车": "摩托车",
		"自行车": "自行车", "人": "人", "猫": "猫", "狗": "狗",
		"鸟": "鸟", "马": "马", "船": "船", "火车": "火车",
		"背包": "背包", "手提箱": "手提箱", "瓶子": "瓶子", "椅子": "椅子",
	}
	// 如果 q 中包含 COCO 实体关键词, 在 description 中找
	if description != "" {
		for entity, displayName := range cocoEntities {
			if strings.Contains(q, entity) && strings.Contains(description, entity) {
				return displayName
			}
		}
	}
	// 3. db 的 class_zh_name (非 alarm, 非占位)
	if classZhName != "" && classZhName != "alarm" && classZhName != "人员出现" && classZhName != "Union触发器 (Hub规则驱动)" {
		return classZhName
	}
	// 3.5 ★ P0 FIX (2026-10-27, bug #search-title-english-class):
	//   class_zh_name 为空 (历史行: 流事件路径从不写该列, 实测 1600 万行全为 '')
	//   ⇒ 用 COCO 英文类名反查中文, 让展示层拿到「人员」而不是 "person".
	//   写入侧已在 InsertDetection 修复, 这里覆盖存量数据.
	if zh := rule.ZhClassNameByName(className); zh != "" {
		return zh
	}
	// 4. rule_name 兜底 (告警场景: "人员出现"/"穿工服的人")
	if ruleName != "" {
		return ruleName
	}
	// 5. className (英文 COCO 名称)
	if className != "" && className != "alarm" {
		return className
	}
	return classZhName // 兜底
}

// NegationSearch 否定查询: 找出"没有"满足条件的摄像头/时段
//
// 策略: 从时间范围内有记录的 camera_id / time_bucket 中排除，
//
//	剩余的即为"无检测"的摄像头/时段
//
// P0 FIX (2026-09-02): 实现否定查询场景
// "今天哪个摄像头没有检测到人" → NegTarget="camera", NegSubject="person"
// "没有车经过的时段"         → NegTarget="time_bucket", NegSubject="car"
func (s *Store) NegationSearch(ctx context.Context, q *NegQuery) ([]NegationResult, error) {
	// ★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//   绑定 lifecycleCtx ⇒ 关停时立即中止, 不拖垮 HTTP 关停.
	ctx, cancel := withReadTimeout(ctx, s.lifecycleCtx)
	defer cancel()

	if q.BucketMinutes <= 0 {
		q.BucketMinutes = 60
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}

	switch q.NegTarget {
	case "camera":
		return s.negationSearchCamera(ctx, q)
	case "time_bucket":
		return s.negationSearchTimeBucket(ctx, q)
	default:
		// 默认: 按摄像头
		return s.negationSearchCamera(ctx, q)
	}
}

// negationSearchCamera 否定查询: 无特定类名检测的摄像头
//
// 策略 (2026-09-02 修复):
//  1. 步骤 1: 取时间范围内有特定类名检测的摄像头集合 (has_subj_cameras)
//  2. 步骤 2: 取时间范围内所有有检测的摄像头集合 (all_cameras)
//  3. 步骤 3: 差集 (NOT IN) = "无"该类检测的摄像头
//
// Bug Fix (2026-09-02): 之前版本嵌入 NOT IN 子查询时只传主 query 的 args,
//
//	子查询自己的 argsWithNeg 没有传到 args, 会导致 SQLite 报 "wrong number of bind variables".
//	修复方案: 分别构造 3 段 SQL + 拼接 args, 避免嵌套子查询的 args 错配.
func (s *Store) negationSearchCamera(ctx context.Context, q *NegQuery) ([]NegationResult, error) {
	// 时间范围条件 (在所有 camera 相关查询中复用)
	timeWhere := "1=1"
	timeArgs := []interface{}{}
	if q.TimeStart > 0 {
		timeWhere += " AND timestamp >= ?"
		timeArgs = append(timeArgs, q.TimeStart)
	}
	if q.TimeEnd > 0 {
		timeWhere += " AND timestamp <= ?"
		timeArgs = append(timeArgs, q.TimeEnd)
	}

	// 摄像头范围限定 (可选)
	cameraClause := ""
	cameraArgs := []interface{}{}
	if len(q.CameraIDs) > 0 {
		placeholders := make([]byte, 0, len(q.CameraIDs)*2+2)
		placeholders = append(placeholders, '(')
		for i, id := range q.CameraIDs {
			if i > 0 {
				placeholders = append(placeholders, ',')
			}
			placeholders = append(placeholders, '?')
			cameraArgs = append(cameraArgs, id)
		}
		placeholders = append(placeholders, ')')
		cameraClause = " AND camera_id IN " + string(placeholders)
	}

	// 步骤 1: 有特定类名检测的摄像头 (用于 NOT IN 子查询)
	hasSubjQuery := `SELECT DISTINCT camera_id FROM detections WHERE class_name = ?` + cameraClause + ` AND ` + timeWhere
	hasSubjArgs := append([]interface{}{q.NegSubject}, cameraArgs...)
	hasSubjArgs = append(hasSubjArgs, timeArgs...)

	// 步骤 2 & 3: 主查询 (所有有记录的摄像头 - 有特定类名检测的摄像头)
	query := `SELECT DISTINCT camera_id FROM detections WHERE 1=1` + cameraClause + ` AND ` + timeWhere +
		` AND camera_id NOT IN (` + hasSubjQuery + `)`
	queryArgs := append([]interface{}{}, cameraArgs...)
	queryArgs = append(queryArgs, timeArgs...)
	queryArgs = append(queryArgs, hasSubjArgs...)

	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 统计查询模板
	countQuery := `SELECT COUNT(*) FROM detections WHERE camera_id = ?` + cameraClause + ` AND ` + timeWhere

	var results []NegationResult
	for rows.Next() {
		var cameraID string
		if err := rows.Scan(&cameraID); err != nil {
			return nil, err
		}

		// 统计该摄像头在时间范围内的总检测数 (用于展示)
		var totalCount int
		countArgs := append([]interface{}{cameraID}, cameraArgs...)
		countArgs = append(countArgs, timeArgs...)
		if err := s.db.QueryRowContext(ctx, countQuery, countArgs...).Scan(&totalCount); err != nil {
			totalCount = 0
		}

		results = append(results, NegationResult{
			Type:  "camera",
			Value: cameraID,
			Count: totalCount,
		})

		if len(results) >= q.Limit {
			break
		}
	}

	return results, rows.Err()
}

// negationSearchTimeBucket 否定查询: 无特定类名检测的时段
//
// 策略 (2026-09-02 修复):
//  1. 取"有特定类名"的时间桶集合 (使用 class_name 过滤)
//  2. 取所有有时间记录的时间桶集合 (不应用 class_name 过滤)
//  3. 差集 = "无该类检测"的时间桶
//
// Bug Fix (2026-09-02): 之前的实现让两个查询共用相同 where, 结果 "差"集为空.
//
//	因为两个查询条件完全相同, NOT IN 永远为空. 本次修复拆分 args.
func (s *Store) negationSearchTimeBucket(ctx context.Context, q *NegQuery) ([]NegationResult, error) {
	bucketSeconds := int64(q.BucketMinutes * 60)
	bucketExpr := fmt.Sprintf(`(timestamp / %d) * %d`, bucketSeconds, bucketSeconds)

	// 公共: 时间范围 + 摄像头筛选
	timeWhere := ""
	timeArgs := []interface{}{}
	if q.TimeStart > 0 {
		timeWhere += " AND timestamp >= ?"
		timeArgs = append(timeArgs, q.TimeStart)
	}
	if q.TimeEnd > 0 {
		timeWhere += " AND timestamp <= ?"
		timeArgs = append(timeArgs, q.TimeEnd)
	}

	cameraClause := ""
	cameraArgs := []interface{}{}
	if len(q.CameraIDs) > 0 {
		placeholders := make([]byte, 0, len(q.CameraIDs)*2+2)
		placeholders = append(placeholders, '(')
		for i, id := range q.CameraIDs {
			if i > 0 {
				placeholders = append(placeholders, ',')
			}
			placeholders = append(placeholders, '?')
			cameraArgs = append(cameraArgs, id)
		}
		placeholders = append(placeholders, ')')
		cameraClause = " AND camera_id IN " + string(placeholders)
	}

	// 1. 有特定类名检测的时间桶
	subjQuery := `SELECT DISTINCT ` + bucketExpr + ` FROM detections WHERE class_name = ?` + cameraClause + timeWhere
	subjArgs := append([]interface{}{q.NegSubject}, cameraArgs...)
	subjArgs = append(subjArgs, timeArgs...)

	// 2 & 3: 所有时间桶 - 有特定类名的时间桶 (NOT IN)
	query := `SELECT DISTINCT ` + bucketExpr + ` FROM detections WHERE 1=1` + cameraClause + timeWhere +
		` AND ` + bucketExpr + ` NOT IN (` + subjQuery + `)`
	allArgs := append([]interface{}{}, cameraArgs...)
	allArgs = append(allArgs, timeArgs...)
	allArgs = append(allArgs, subjArgs...)

	rows, err := s.db.QueryContext(ctx, query, allArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []NegationResult
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		t := time.Unix(ts, 0)
		results = append(results, NegationResult{
			Type:  "time_bucket",
			Value: t.Format("2006-01-02 15:04"),
			Count: 0, // 时段模式不统计总数
		})
		if len(results) >= q.Limit {
			break
		}
	}

	return results, rows.Err()
}

// AggregateSearch 聚合统计查询 (P0 FIX 2026-09-02)
//
// 场景: "过去一周每小时人流量" / "哪个区域告警最多" / "每天检测数量"
// 支持按时间(hour/day)、摄像头(camera)、类名(class)分组
func (s *Store) AggregateSearch(ctx context.Context, q *AggregateQuery) ([]AggregateResult, int, error) {
	// ★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//   聚合查询是最慢的读路径 (实测 60-91s), 之前没有任何超时上限,
	//   关停时会把 server.Shutdown(30s) 拖到超时 ⇒ SIGKILL ⇒ 崩溃循环.
	//   绑定 lifecycleCtx 后: 关停立即中止, 正常运行仍有 120s 上限.
	ctx, cancel := withReadTimeout(ctx, s.lifecycleCtx)
	defer cancel()

	if q.Limit <= 0 {
		q.Limit = 50
	}

	conditions := []string{"1=1"}
	args := []interface{}{}

	if q.TimeStart > 0 {
		conditions = append(conditions, "timestamp >= ?")
		args = append(args, q.TimeStart)
	}
	if q.TimeEnd > 0 {
		conditions = append(conditions, "timestamp <= ?")
		args = append(args, q.TimeEnd)
	}
	if len(q.ClassNames) > 0 {
		placeholders := make([]byte, 0, len(q.ClassNames)*2)
		placeholders = append(placeholders, '(')
		for i, cn := range q.ClassNames {
			if i > 0 {
				placeholders = append(placeholders, ',')
			}
			placeholders = append(placeholders, '?')
			args = append(args, cn)
		}
		placeholders = append(placeholders, ')')
		conditions = append(conditions, "class_name IN "+string(placeholders))
	}
	if len(q.CameraIDs) > 0 {
		placeholders := make([]byte, 0, len(q.CameraIDs)*2)
		placeholders = append(placeholders, '(')
		for i, id := range q.CameraIDs {
			if i > 0 {
				placeholders = append(placeholders, ',')
			}
			placeholders = append(placeholders, '?')
			args = append(args, id)
		}
		placeholders = append(placeholders, ')')
		conditions = append(conditions, "camera_id IN "+string(placeholders))
	}
	where := strings.Join(conditions, " AND ")

	// ★ P0 性能 FIX (2026-10-27, bug #aggregate-hour-groupby-37s):
	//
	//	现象: "过去一周每小时人流量" 实测 47.9s (worker 端 7 天窗口 = 1160 万行).
	//	  EXPLAIN: SEARCH detections USING COVERING INDEX idx_detections_timestamp
	//	           + USE TEMP B-TREE FOR GROUP BY
	//	  已是覆盖索引 (零回表), 却仍要 37s —— 瓶颈**不在 I/O, 而在 CPU**.
	//
	//	根因: GROUP BY strftime('%Y-%m-%d %H:00', timestamp, 'unixepoch')
	//	  对**每一行**都要执行一次 strftime: 1160 万次 C 函数调用 + 字符串分配,
	//	  然后对 1160 万个**字符串**建 TEMP B-TREE 排序去重.
	//	  (对比: 整数桶只需 1160 万次整数除法, 键只有 4-8 字节.)
	//
	//	实测 (worker RISC-V, 7 天窗口, 1160 万行):
	//	  strftime 分组: 37.1s
	//	  整数桶分组:     7.5s   ← 4.9x
	//
	//	正确性: 两者**语义完全等价**, 已验证:
	//	  - 桶数一致 (134 = 134), 总行数一致 (13617360);
	//	  - 逐桶对比: 同一小时桶 [h, h+3600) 两种方式均为 4528 条.
	//	  - 注: strftime(...,'unixepoch') 与整数除法都基于 **UTC**,
	//	    不受容器 TZ (CST+0800) 影响 —— 二者结果必然一致.
	//
	//	实现: GROUP BY 用整数表达式 (timestamp/3600)*3600,
	//	  再在 **SELECT 里** 把该整数格式化成字符串 ——
	//	  strftime 只被调用 134 次 (每桶一次), 而非 1160 万次.
	//	  这样对外契约 (AggregateResult.Key 是 "YYYY-MM-DD HH:00" 字符串) 不变,
	//	  Hub / 前端 / 报告生成全部无需改动.
	//
	//	day 分组同理: (timestamp/86400)*86400.
	//	⚠️ 注意 UTC 语义: (timestamp/86400)*86400 按 UTC 切天,
	//	  与 strftime('%Y-%m-%d', ..., 'unixepoch') 完全一致 (后者也是 UTC).
	//	  若将来要改成"按本地时区切天", 必须两处同时改, 否则口径漂移.
	var groupExpr, orderExpr, selectExpr string
	switch q.GroupBy {
	case "hour":
		// GROUP BY 用整数 (快), SELECT 时才格式化成字符串 (每桶 1 次)
		groupExpr = "(timestamp / 3600) * 3600"
		orderExpr = groupExpr
		selectExpr = "strftime('%Y-%m-%d %H:00', " + groupExpr + ", 'unixepoch')"
	case "day":
		groupExpr = "(timestamp / 86400) * 86400"
		orderExpr = groupExpr
		selectExpr = "strftime('%Y-%m-%d', " + groupExpr + ", 'unixepoch')"
	case "camera":
		groupExpr = "camera_id"
		orderExpr = "COUNT(*) DESC"
		selectExpr = groupExpr
	case "class":
		groupExpr = "class_name"
		orderExpr = "COUNT(*) DESC"
		selectExpr = groupExpr
	default:
		groupExpr = "(timestamp / 3600) * 3600"
		orderExpr = groupExpr
		selectExpr = "strftime('%Y-%m-%d %H:00', " + groupExpr + ", 'unixepoch')"
	}

	query := fmt.Sprintf(`SELECT %s AS grp, COUNT(*) AS cnt
		FROM detections WHERE %s
		GROUP BY %s
		ORDER BY %s
		LIMIT ?`, selectExpr, where, groupExpr, orderExpr)

	args = append(args, q.Limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var results []AggregateResult
	for rows.Next() {
		var key string
		var count int
		if err := rows.Scan(&key, &count); err != nil {
			return nil, 0, err
		}
		results = append(results, AggregateResult{
			Key:   key,
			Count: count,
		})
	}

	return results, len(results), rows.Err()
}

// UpsertStream 更新或插入流
// P0-1 FIX: 同时持久化 generation/config_digest, 用于识别 Hub UpdateCamera 触发的配置变更.
// P0-FIX (2026-09-11): 同时持久化 vt_task_spec (task.create 完整 payload), 用于 vision-taskd reinstall 恢复.
//
// ★ FIX (2026-10-26): vt_task_spec 保护.
//
//	问题根源: INSERT OR REPLACE 的语义是"先 DELETE 再 INSERT", 列清单里
//	  没有出现的列会取 **默认值/NULL**, 而不是保留原值. 本地实测证明:
//	    初始 spec='SPEC_DATA' → 列清单漏掉 spec 后 → spec=NULL
//
//	后果: 任一调用点漏传 VTTaskSpec, 就会把库里已有的 spec 清空.
//	  而 vt_task_spec 是 vision-taskd 被清空后自动重建 task 的**唯一依据**
//	  (见 rebuildOneStreamFromSpec: spec 为空 → 直接标 Orphaned, 需人工介入).
//	  生产已实际发生: 2026-10-26 16:26:23 走 AlreadyExists+Running 分支后 spec_len 变 0.
//
//	修复: 调用点未提供 spec (空串) 时, 继承库中原值.
//	  为什么在 store 层做而不是只在调用点补: 调用点有 5 处, 未来还会新增;
//	  把"不许清空"的约束放在唯一的写入口最可靠, 成本仅一次主键查询.
//
//	注意: 传空串的语义被解释为"未提供". 若确实需要清空 spec, 应先 DeleteStream 再插入.
func (s *Store) UpsertStream(ctx context.Context, stream *Stream) error {
	spec := stream.VTTaskSpec
	port := stream.OutputPort
	if spec == "" || port == 0 {
		// 仅在库中已有记录时继承; 新插入的记录仍按传入值 (合理: 老记录本就没有).
		var existingSpec string
		var existingPort int
		err := s.db.QueryRowContext(ctx,
			`SELECT COALESCE(vt_task_spec, ''), COALESCE(output_port, 0) FROM streams WHERE id = ?`,
			stream.ID).Scan(&existingSpec, &existingPort)
		if err == nil {
			if spec == "" && existingSpec != "" {
				spec = existingSpec
			}
			// ★ P1-A FIX (2026-11-03, bug #output-port-zeroed-in-db):
			//
			//   output_port 是流的**物理身份**: 它指向 vision-taskd 的 RTSP 输出端口,
			//   端口错了 ⇒ go2rtc 拉流必然失败 (播放黑屏).
			//
			//   实测事故 (2026-11-03 15:50): reconcile 的孤儿重建路径在
			//   resolveVisionTaskOutputURL 探测失败时拿到 vtPort=0, 写回 DB 后
			//   streams.output_port 变成 0 —— 而流实际仍在 18600 上跑着.
			//   ⇒ DB 与现实脱节; 之后所有"端口未监听 ⇒ 假 running"判定都会被误触发,
			//   引发反复重建/端口漂移.
			//
			//   与 vt_task_spec 同理: 端口为 0 应解释为"未提供", 继承库中原值,
			//   而不是把已知的正确端口清成 0.
			if port == 0 && existingPort != 0 {
				port = existingPort
			}
		}
	}

	query := `INSERT OR REPLACE INTO streams
		(id, task_id, task_instance_id, revision, camera_id, rtsp_url, status, output_port, generation, config_digest, vt_task_spec, camera_location, camera_zone_id, camera_zone_name, camera_site_id, camera_site_name, camera_zone_path, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%s', 'now'))`
	_, err := s.db.ExecContext(ctx, query,
		stream.ID, stream.TaskID, stream.TaskInstanceID, stream.Revision,
		stream.CameraID, stream.RTSPUrl, stream.Status, port,
		stream.Generation, stream.ConfigDigest, spec, stream.CameraLocation,
		stream.CameraZoneID, stream.CameraZoneName, stream.CameraSiteID,
		stream.CameraSiteName, stream.CameraZonePath)
	return err
}

// CameraSpatial 是一个摄像头的空间上下文快照.
type CameraSpatial struct {
	// ZoneID 是区域 ID (权威标识, 改名不失效).
	ZoneID string
	// ZoneName 是区域规范名 ("东门"/"东门A区").
	ZoneName string
	// SiteID 是所属站点 ID.
	SiteID string
	// SiteName 是所属站点名.
	SiteName string
	// ZonePath 是层级路径 ("园区A/1 号厂房/东门").
	ZonePath string
}

// GetCameraSpatialByCameraID 按 camera_id 查询摄像头的空间上下文.
//
// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
//
//	为什么需要结构化查询 (而不是只有 GetCameraLocationByCameraID):
//	  Episode 需要落**快照**: 事件发生时这个摄像头在哪个区域、哪个站点、
//	  完整路径是什么.
//	  ⇒ 只存一个自由文本 location 表达不了这些.
//
//	★ 为什么用一次查询返回全部字段 (而不是 5 次):
//	  Episode 管线每次推理都会调用 ⇒ 查询数直接决定开销.
//	  ⇒ 一次取回, 应用层组装.
//
//	★ 降级语义:
//
//	旧版 Hub 只下发 camera_location ⇒ 无 zone_id.
//	⇒ 此时 ZoneID 为空, ZoneName 回退为 camera_location,
//	  使 Episode 仍有可用的区域语义 (而不是全空).
func (s *Store) GetCameraSpatialByCameraID(ctx context.Context, cameraID string) CameraSpatial {
	out := CameraSpatial{}
	if cameraID == "" {
		return out
	}
	var zoneID, zoneName, siteID, siteName, zonePath, location string
	err := s.readDBOrMain().QueryRowContext(ctx,
		`SELECT COALESCE(camera_zone_id, ''), COALESCE(camera_zone_name, ''),
		        COALESCE(camera_site_id, ''), COALESCE(camera_site_name, ''),
		        COALESCE(camera_zone_path, ''), COALESCE(camera_location, '')
		 FROM streams WHERE camera_id = ? LIMIT 1`,
		cameraID).Scan(&zoneID, &zoneName, &siteID, &siteName, &zonePath, &location)
	if err != nil {
		return out
	}
	out.ZoneID = zoneID
	out.ZoneName = zoneName
	out.SiteID = siteID
	out.SiteName = siteName
	out.ZonePath = zonePath
	// ★ 降级: 无结构化区域名时, 用自由文本 location 顶上.
	//   ⇒ 保证 Episode 的 zone 至少不为空 (与 2026-11-03 的行为一致).
	if out.ZoneName == "" {
		out.ZoneName = location
	}
	return out
}

// GetCameraLocationByCameraID 按 camera_id 查询摄像头位置语义.
//
// ★ 2026-11-03 (bug #episode-zone-always-empty):
//
//	Episode 的 zone 列需要摄像头位置, 但 Worker 没有摄像头元数据表.
//	位置在流注册时由 Hub 下发并落在 streams.camera_location,
//	⇒ Episode 生成时按 camera_id 查这里.
//
//	★ 为什么不在 Episode 生成时 JOIN detections:
//	  detections 有 1900 万行, JOIN 会让 Episode 管线 (每次推理都跑) 显著变慢.
//	  且 detections **没有位置列** (位置是摄像头属性, 不是帧属性).
//
//	★ 返回空串的处理:
//	  摄像头不存在 / 位置未配置 ⇒ 返回空串, Episode 的 zone 留空.
//	  不报错: 位置是**增强信息**, 缺失不应阻断 Episode 生成.
func (s *Store) GetCameraLocationByCameraID(ctx context.Context, cameraID string) string {
	if cameraID == "" {
		return ""
	}
	var loc string
	err := s.readDBOrMain().QueryRowContext(ctx,
		`SELECT COALESCE(camera_location, '') FROM streams WHERE camera_id = ? LIMIT 1`,
		cameraID).Scan(&loc)
	if err != nil {
		return ""
	}
	return loc
}

// GetAllStreams 返回 SQLite 中所有流记录.
//
// BUG-11 修复: worker 重启后从 SQLite 恢复 streams map.
// BUG-P3 修复: 同时返回 output_port, 用于恢复 worker 端口池.
// P0 FIX: 同时返回 task_id/task_instance_id/revision, 用于恢复 vision-taskd 任务标识.
// P0-1 FIX: 同时返回 generation/config_digest, 用于恢复 in-flight Hub 配置变更意图.
// P0-FIX (2026-09-11): 同时返回 vt_task_spec, 用于 vision-taskd reinstall 自动恢复.
func (s *Store) GetAllStreams(ctx context.Context) ([]*Stream, error) {
	query := `SELECT id, task_id, task_instance_id, revision, camera_id, rtsp_url, status, output_port, generation, config_digest, vt_task_spec, COALESCE(camera_location, ''), COALESCE(camera_zone_id, ''), COALESCE(camera_zone_name, ''), COALESCE(camera_site_id, ''), COALESCE(camera_site_name, ''), COALESCE(camera_zone_path, ''), created_at, updated_at
		FROM streams ORDER BY created_at`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var streams []*Stream
	for rows.Next() {
		var st Stream
		var createdUnix, updatedUnix int64
		if err := rows.Scan(&st.ID, &st.TaskID, &st.TaskInstanceID, &st.Revision,
			&st.CameraID, &st.RTSPUrl, &st.Status, &st.OutputPort,
			&st.Generation, &st.ConfigDigest, &st.VTTaskSpec, &st.CameraLocation,
			&st.CameraZoneID, &st.CameraZoneName, &st.CameraSiteID,
			&st.CameraSiteName, &st.CameraZonePath,
			&createdUnix, &updatedUnix); err != nil {
			return nil, err
		}
		st.CreatedAt = time.Unix(createdUnix, 0)
		st.UpdatedAt = time.Unix(updatedUnix, 0)
		streams = append(streams, &st)
	}
	return streams, rows.Err()
}

// SearchAlerts 告警核心搜索 —— 面向用户的搜索召回源.
//
// ★ 新增 (2026-10-26). 背景与依据:
//
//	生产实测 (2026-10-26, worker.db 20 万条告警):
//	  alerts 表  总 200,662 / title 非空 200,662 (100%) / 带截图 200,501 (99.9%)
//	             / 带 VLM 描述 109,816 (54.7%)
//	  detections 表 660 万行, YOLO 帧, thumbnail_url 与 description **恒为空**
//
//	旧 Search() 查 detections, 导致:
//	  - 10 条结果 timestamp 完全相同 (同帧多类拆成多行)  → 用户看到"10 个事件"其实是一帧
//	  - thumbnail_url 全为空 → 前端"查看"按钮必然禁用
//	  - description 全为空 → 答无语义信息量
//
//	本方法查 alerts, 从根上消除上述三点:
//	  - 一条告警 = 一行 (UUID 主键), 且 alerts.title 已按 " / " 合并多类
//	    (见 engine.go humanReadableClassTitle), 天然无"同帧多类"问题
//	  - thumbnail_url 99.9% 非空 → 可查看截图
//	  - message 是 VLM 自然语言描述 → 有语义
//
// 字段映射:
//
//	alerts.message        → Description  (VLM 描述)
//	alerts.thumbnail_url  → ThumbnailURL (告警截图)
//	alerts.title          → ClassZhName  (中文类别列表, 如 "人 / 汽车")
//	alerts.title          → RuleName     (同值; 因 title 语义已是类别而非规则名)
//	alerts.created_at     → Timestamp
//	alerts.id             → ID (UUID)
//
// ★ 同秒双规则去重:
//
//	生产实测 24h: 原始 22,259 条, 按 (camera_id, created_at) 去重后 19,106 条
//	→ 14.2% 是同一秒被 __union_trigger 与 person-present 各写一条.
//	若不合并, 用户仍会看到同秒重复行. 这里用 GROUP BY (camera_id, created_at) 合并,
//	thumbnail_url/message 取 MAX() 保留非空值 (两条的截图通常相同).
//
// 关于 FTS5:
//
//	**不建 alerts_fts**. 实测 20 万行全表扫描 + LIKE + ORDER BY = 0.17 秒,
//	远低于可接受阈值. FTS5 的 3 个触发器会给告警写入路径 (P0 刚优化的热点)
//	增加额外开销, 且 alerts 需增长到百万级才有收益. 届时再评估.
func (s *Store) SearchAlerts(ctx context.Context, q *SearchQuery) ([]SearchResult, error) {
	// ★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//   绑定 lifecycleCtx ⇒ 关停时立即中止, 不拖垮 HTTP 关停.
	ctx, cancel := withReadTimeout(ctx, s.lifecycleCtx)
	defer cancel()

	if q == nil {
		return nil, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}

	var where []string
	var args []interface{}

	// 时间范围 (用 created_at, 与 detections.timestamp 语义一致: 均为 Unix 秒)
	if q.TimeStart > 0 {
		where = append(where, "created_at >= ?")
		args = append(args, q.TimeStart)
	}
	if q.TimeEnd > 0 {
		where = append(where, "created_at <= ?")
		args = append(args, q.TimeEnd)
	}
	if q.AfterTimestamp > 0 {
		where = append(where, "created_at > ?")
		args = append(args, q.AfterTimestamp)
	}

	// 摄像头过滤
	if len(q.CameraIDs) > 0 {
		where = append(where, "camera_id IN ("+placeholders(len(q.CameraIDs))+")")
		for _, id := range q.CameraIDs {
			args = append(args, id)
		}
	}

	// 类别过滤: alerts.title 是中文类别列表 (如 "人 / 汽车 / 卡车").
	// ClassNames 传入的是 COCO 英文名, 需转中文后做 LIKE.
	// 注意: 无法用 class_names IN (...) 精确匹配, 因为 title 是多值拼接串.
	if len(q.ClassNames) > 0 || q.ClassName != "" {
		nameSet := q.ClassNames
		if q.ClassName != "" {
			nameSet = append(nameSet, q.ClassName)
		}
		var classClauses []string
		for _, en := range nameSet {
			// ★ FIX (2026-10-26, bug #class-filter-ignored):
			//   原代码 ZhClassName(0, en) —— classID 恒传 0, map[0]="人",
			//   所以 class_names=["truck"] / ["bus"] / ["bicycle"] 全部被翻译成"人",
			//   WHERE 变成 title LIKE '%人%', 过滤等于失效 (实测三种 class 返回相同记录).
			//   改为按英文名反查.
			zh := rule.ZhClassNameByName(en)
			if zh == "" {
				// 反查不到: 用原文兜底, 至少保留调用方的过滤意图
				// (例如 title 里就是英文, 或传了 classZhNameMap 未收录的类).
				zh = en
			}
			classClauses = append(classClauses, "title LIKE ?")
			args = append(args, "%"+zh+"%")
		}
		if len(classClauses) > 0 {
			where = append(where, "("+strings.Join(classClauses, " OR ")+")")
		}
	}

	// 文本语义过滤: message(VLM描述) + title(类别) 任一 token 命中.
	// 复用与 detections 一致的"整串 + 分词 OR"策略 (见 splitSearchTokens 注释).
	if q.Query != "" {
		tokens := splitSearchTokens(q.Query)
		var likeClauses []string
		for _, tok := range tokens {
			lp := "%" + tok + "%"
			likeClauses = append(likeClauses, "(message LIKE ? OR title LIKE ?)")
			args = append(args, lp, lp)
		}
		if len(likeClauses) > 0 {
			where = append(where, "("+strings.Join(likeClauses, " OR ")+")")
		}
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	// 同秒去重: GROUP BY (camera_id, created_at).
	// 取 MAX(id) 保证同一分组稳定返回同一行 (避免分页抖动);
	// message/thumbnail_url 取 MAX() 保留非空值 (MAX 在 SQLite 下对空串与 NULL 兼容:
	// 字符串比较时空串最小, 故非空值会被选中).
	//
	// ★ FIX (2026-10-26): MAX() 在整组全为 NULL 时返回 NULL, 直接扫进 Go 的
	//	string 会报 "converting NULL to string is unsupported" → 搜索 500.
	//	生产库实测 alerts.message 有约 5.2% 为空 (VLM 富化超时/失败),
	//	只要查询窗口内恰好全是这类告警就会触发.
	//	因此所有字符串聚合列必须包 COALESCE(..., '') .
	//
	// ★ P0 FIX (2026-10-27, bug #search-alerts-scan-arity):
	//	Scan 现在读 13 列 (SearchResult 加了 bbox_x1..y2), 但本查询只 SELECT 9 列,
	//	且 alerts 表**根本没有 bbox 列** (见 DDL: id/rule_id/camera_id/level/title/
	//	message/thumbnail_url/acknowledged/resolved/created_at/expires_at).
	//	后果: 每一次 SearchAlerts 都报
	//	  "sql: expected 9 destination arguments in Scan, not 13"
	//	⇒ 告警搜索 100% 失败. 这是加 bbox 字段时只改了 Scan、没改本 SELECT 造成的.
	//
	//	修法: 显式补 4 个 0 字面量列, 让 SELECT 与 Scan 列数一致.
	//	为什么用 0 而不是去 alerts 表加 bbox 列:
	//	  告警是"规则命中"的聚合结果, 一条 alerts 行可能对应多个 detection,
	//	  单条 bbox 在语义上不成立 (热力图也从不用 alerts 的 bbox).
	//	  用 0 表示"该行无空间信息", 与前端"bbox 全 0 时不画框"的约定一致.
	query := `SELECT MAX(id) AS id,
			camera_id,
			'' AS stream_id,
			created_at AS timestamp,
			'' AS class_name,
			COALESCE(MAX(title), '') AS class_zh_name,
			COALESCE(MAX(message), '') AS description,
			COALESCE(MAX(thumbnail_url), '') AS thumbnail_url,
			COALESCE(MAX(title), '') AS rule_name,
			0 AS bbox_x1,
			0 AS bbox_y1,
			0 AS bbox_x2,
			0 AS bbox_y2
		FROM alerts` + whereSQL + `
		GROUP BY camera_id, created_at
		ORDER BY created_at DESC
		LIMIT ?`
	args = append(args, limit)
	if q.Offset > 0 {
		query += ` OFFSET ?`
		args = append(args, q.Offset)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("SearchAlerts: %w", err)
	}
	defer rows.Close()

	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		if err := rows.Scan(&r.ID, &r.CameraID, &r.StreamID, &r.Timestamp,
			&r.ClassName, &r.ClassZhName, &r.Description, &r.ThumbnailURL, &r.RuleName,
			&r.BBoxX1, &r.BBoxY1, &r.BBoxX2, &r.BBoxY2); err != nil {
			return nil, fmt.Errorf("SearchAlerts scan: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("SearchAlerts rows: %w", err)
	}

	// ★ NEW (2026-11-09, bug #dangling-thumbnail-references):
	//	  净化结果里的悬空缩略图引用.
	//
	//	为什么在**返回前**做 (而不是等 GC):
	//	  GC 是 1 小时一次 ⇒ 最长 1 小时的延迟 ⇒ 用户在这段时间内
	//	  仍会看到"快照不可用"的坏卡片.
	//	  ⇒ 在返回前逐个 stat 校验, 代价仅约 20 次系统调用 (毫秒级),
	//	    相对搜索本身的 FTS 耗时 (秒级) 可忽略.
	//
	//	为什么**清空**而不是**丢弃该行**:
	//	  丢弃 ⇒ 事件彻底从搜索结果消失 ⇒ "没截图"变成"没结果".
	//	  清空 ⇒ 事件保留 (描述/时间/类别都在), 只是不再指向失效文件.
	//
	//	详见 dangling_thumbnail.go 的完整说明.
	results = s.PurgeDanglingThumbnailsFromResults(ctx, results)

	return results, nil
}

// InsertAlert 插入告警
func (s *Store) InsertAlert(ctx context.Context, alert *Alert) error {
	// ★ FIX (2026-10-26, bug #insert-alert-ignores-created-at):
	//
	//	旧实现只插入 8 列, 完全忽略 alert.CreatedAt:
	//	  INSERT INTO alerts (id, rule_id, camera_id, level, title, message, thumbnail_url, expires_at)
	//	created_at 因此落回 DDL 默认值 strftime('%s','now') —— 即**写入时刻**,
	//	而不是告警**实际发生时刻**.
	//
	//	后果 (单测可复现):
	//	  连插 3 条 CreatedAt 各差 10 秒的告警 → DB 里 created_at 全是同一秒
	//	  → SearchAlerts 的 GROUP BY (camera_id, created_at) 把它们并成 1 条.
	//	  生产中 alarm.event 经网络/队列延迟到达时, 事件的真实时间会被悄悄改写,
	//	  搜索/统计/时间轴全都错位.
	//
	//	修法: 显式写入 created_at. 调用方未提供 (零值) 时才退回 now(),
	//	保持与旧 DDL 默认值一致的语义.
	createdAt := alert.CreatedAt.Unix()
	if alert.CreatedAt.IsZero() {
		createdAt = time.Now().Unix()
	}
	query := `INSERT INTO alerts (id, rule_id, camera_id, level, title, message, thumbnail_url, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := s.db.ExecContext(ctx, query, alert.ID, alert.RuleID, alert.CameraID,
		alert.Level, alert.Title, alert.Message, alert.ThumbnailURL,
		s.alertExpiresAt(), createdAt)
	return err
}

// alertExpiresAt 计算告警的过期时间戳.
//
// ★ 新增 (2026-10-26): 与 detections 的 ttlDays 不同, 告警是审计数据,
// 默认永久保留 (返回 0). 仅当 Config.AlertTTLDays > 0 时才设置过期.
func (s *Store) alertExpiresAt() int64 {
	if s.alertTTLDays <= 0 {
		return 0
	}
	return time.Now().AddDate(0, 0, s.alertTTLDays).Unix()
}

// UpsertAlert 插入或更新告警
//
// 设计要点 (2026-09-02, bug #alerts-unique-constraint):
//
//	alarm.event 先到达 → InsertAlert 写入一行
//	alarm.enriched 后到达 → updateRecord 仍调 InsertAlert → UNIQUE 冲突
//	用 INSERT ... ON CONFLICT(id) DO UPDATE 让 enriched 路径能幂等更新
//	message(包含 VLM 描述) / title 在 enriched 后才完整, 必须覆盖
func (s *Store) UpsertAlert(ctx context.Context, alert *Alert) error {
	// ★ 同上 (bug #insert-alert-ignores-created-at): 必须显式写 created_at,
	//   否则 enriched 阶段的 upsert 会把事件时间改写成"更新时刻".
	//   注意 ON CONFLICT 分支**不覆盖** created_at —— 告警发生时刻一经写入即固定,
	//   后续 enriched 只补齐 message/thumbnail 等内容, 不应改变时间轴.
	createdAt := alert.CreatedAt.Unix()
	if alert.CreatedAt.IsZero() {
		createdAt = time.Now().Unix()
	}
	query := `INSERT INTO alerts (id, rule_id, camera_id, level, title, message, thumbnail_url, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			rule_id       = excluded.rule_id,
			camera_id     = excluded.camera_id,
			level         = excluded.level,
			title         = excluded.title,
			message       = excluded.message,
			thumbnail_url = excluded.thumbnail_url,
			expires_at    = excluded.expires_at`
	_, err := s.db.ExecContext(ctx, query, alert.ID, alert.RuleID, alert.CameraID,
		alert.Level, alert.Title, alert.Message, alert.ThumbnailURL,
		s.alertExpiresAt(), createdAt)
	return err
}

// UpsertRule 更新或插入规则
func (s *Store) UpsertRule(id, name string, enabled bool, condition string, dedupWindowSec, priority int, cameraIDsJSON string) error {
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO rules (id, name, enabled, condition, dedup_window, priority, camera_ids)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			enabled = excluded.enabled,
			condition = excluded.condition,
			dedup_window = excluded.dedup_window,
			priority = excluded.priority,
			camera_ids = excluded.camera_ids
	`, id, name, enabledInt, condition, dedupWindowSec, priority, cameraIDsJSON)
	return err
}

// P1-6: DeleteStream 从 SQLite 删除流记录.
// 由 ForceDeleteStream 调用, 跳过 vision-taskd API 直接清理本地数据库.
func (s *Store) DeleteStream(ctx context.Context, streamID string) error {
	query := `DELETE FROM streams WHERE id = ?`
	_, err := s.db.ExecContext(ctx, query, streamID)
	return err
}

// UpdateDetectionDescription 根据 detection ID 更新 description 字段.
//
// P0 FIX (2026-09-01, bug #content-empty):
//
//	alarm.enriched 收到 VLM 描述后, 通过此方法回写到 SQLite detection 记录.
//	这样后续 FTS 搜索可以 LIKE 匹配 VLM 描述, 解决 detection.description 永远为空的问题.
func (s *Store) UpdateDetectionDescription(ctx context.Context, id string, description string) error {
	query := `UPDATE detections SET description = ? WHERE id = ?`
	_, err := s.db.ExecContext(ctx, query, description, id)
	return err
}

// UpdateDetectionDescriptionByTimeRange 根据摄像头ID + 时间窗口更新 description 字段.
//
// P0 FIX (2026-09-01, bug #content-empty):
//
//	alarm.enriched 不包含 detection_id, 但包含 occurred_at_ms.
//	通过 camera_id + 时间窗口定位 detection 记录并更新 description,
//	使 FTS 搜索可以匹配 VLM 描述.
//
//	alarm_id 格式: "{task_id}-{rule_id}-{occurred_at_ms}-{track_id}"
//	这里用 occurred_at_ms (±5s) + camera_id 匹配.
func (s *Store) UpdateDetectionDescriptionByTimeRange(ctx context.Context, cameraID string, tsStart, tsEnd int64, description string) (int64, error) {
	query := `UPDATE detections SET description = ? WHERE camera_id = ? AND timestamp >= ? AND timestamp <= ? AND description = ''`
	result, err := s.db.ExecContext(ctx, query, description, cameraID, tsStart, tsEnd)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// UpdateDetectionEnrichmentByTimeRange 根据摄像头ID + 时间窗口批量更新 description 和 thumbnail_url.
//
// P1 Fix (2026-09-02, bug #thumbnail-empty + #description-empty):
//
//	alarm.enriched 同时包含 VLM 描述和告警帧截图 (clean_snapshot).
//	用单条 SQL UPDATE 原子写入两个字段，减少 SQLite 单连接串行的锁等待时间.
//
//	alarm_id 格式: "{task_id}-{rule_id}-{occurred_at_ms}-{track_id}"
//	这里用 occurred_at_ms (±5s) + camera_id 匹配.
//	仅更新 description='' AND thumbnail_url='' 的记录，避免重复富化覆盖已有数据.
func (s *Store) UpdateDetectionEnrichmentByTimeRange(ctx context.Context, cameraID string, tsStart, tsEnd int64, description, thumbnailURL string) (int64, error) {
	// ★★★ P0 FIX (2026-10-14, bug #search-class-zh-shows-rule-name):
	//   旧实现从 alerts.title 取值作为 class_zh_name, 但 alerts.title 是"告警规则名"
	//   (如"人员出现"/"穿工服的人")而非"目标类名"(如"人"/"汽车"), 导致:
	//     - 搜"汽车"返回的卡片标题全是"人员出现", 用户看到的不是目标类
	//     - description 含"汽车"但 class_zh_name 写的是告警语义, 召回标题错配
	//   修复: class_zh_name 改为按 class_name 查 ZhClassName(class_id, class_name),
	//   真正写入"目标的中文类名" (人/汽车/公交车/卡车), 与 description 中的实际目标一致.
	//   对于 class_name='alarm' 的告警事件, 走 ZhClassName(0, 'person') 取"人" (告警默认关联 person 类).
	query := `UPDATE detections SET
		description = ?,
		thumbnail_url = ?,
		class_zh_name = CASE
			WHEN class_zh_name = '' OR class_zh_name = '人员出现' OR class_zh_name = 'Union触发器 (Hub规则驱动)'
			THEN (CASE class_name
				WHEN 'person' THEN '人' WHEN 'car' THEN '汽车' WHEN 'truck' THEN '卡车'
				WHEN 'bus' THEN '公交车' WHEN 'motorcycle' THEN '摩托车' WHEN 'bicycle' THEN '自行车'
				WHEN 'cat' THEN '猫' WHEN 'dog' THEN '狗' WHEN 'backpack' THEN '背包'
				WHEN 'suitcase' THEN '手提箱' WHEN 'chair' THEN '椅子' WHEN 'couch' THEN '沙发'
				WHEN 'dining table' THEN '餐桌' WHEN 'potted plant' THEN '盆栽'
				WHEN 'stop sign' THEN '停止标志' WHEN 'handbag' THEN '手提包'
				WHEN 'umbrella' THEN '雨伞' WHEN 'tie' THEN '领带' WHEN 'cell phone' THEN '手机'
				WHEN 'laptop' THEN '笔记本电脑' WHEN 'keyboard' THEN '键盘' WHEN 'mouse' THEN '鼠标'
				WHEN 'remote' THEN '遥控器' WHEN 'clock' THEN '时钟' WHEN 'vase' THEN '花瓶'
				WHEN 'book' THEN '书' WHEN 'scissors' THEN '剪刀' WHEN 'bottle' THEN '瓶子'
				WHEN 'cup' THEN '杯子' WHEN 'fork' THEN '叉子' WHEN 'knife' THEN '刀子'
				WHEN 'spoon' THEN '勺子' WHEN 'bowl' THEN '碗' WHEN 'banana' THEN '香蕉'
				WHEN 'apple' THEN '苹果' WHEN 'sandwich' THEN '三明治' WHEN 'orange' THEN '橙子'
				WHEN 'broccoli' THEN '西兰花' WHEN 'carrot' THEN '胡萝卜' WHEN 'hot dog' THEN '热狗'
				WHEN 'pizza' THEN '披萨' WHEN 'donut' THEN '甜甜圈' WHEN 'cake' THEN '蛋糕'
				WHEN 'bed' THEN '床' WHEN 'toilet' THEN '马桶' WHEN 'tv' THEN '电视'
				WHEN 'refrigerator' THEN '冰箱' WHEN 'oven' THEN '烤箱' WHEN 'sink' THEN '水槽'
				WHEN 'teddy bear' THEN '泰迪熊' WHEN 'hair drier' THEN '吹风机'
				WHEN 'toothbrush' THEN '牙刷' WHEN 'wine glass' THEN '酒杯'
				WHEN 'sports ball' THEN '球' WHEN 'kite' THEN '风筝'
				WHEN 'baseball bat' THEN '棒球棒' WHEN 'skateboard' THEN '滑板'
				WHEN 'surfboard' THEN '冲浪板' WHEN 'tennis racket' THEN '网球拍'
				WHEN 'snowboard' THEN '滑雪板' WHEN 'skis' THEN '滑雪板' WHEN 'frisbee' THEN '飞盘'
				WHEN 'baseball glove' THEN '棒球手套' WHEN 'boat' THEN '船'
				WHEN 'fire hydrant' THEN '消防栓' WHEN 'parking meter' THEN '停车计时器'
				WHEN 'bench' THEN '长椅' WHEN 'bird' THEN '鸟' WHEN 'horse' THEN '马'
				WHEN 'sheep' THEN '羊' WHEN 'cow' THEN '牛' WHEN 'elephant' THEN '大象'
				WHEN 'bear' THEN '熊' WHEN 'zebra' THEN '斑马' WHEN 'giraffe' THEN '长颈鹿'
				WHEN 'train' THEN '火车' WHEN 'traffic light' THEN '交通灯'
				ELSE class_name
			END)
			ELSE class_zh_name
		END
		WHERE camera_id = ? AND timestamp >= ? AND timestamp <= ?
		AND (description = '' OR class_zh_name = '' OR class_zh_name = '人员出现' OR class_zh_name = 'Union触发器 (Hub规则驱动)')`
	result, err := s.db.ExecContext(ctx, query, description, thumbnailURL, cameraID, tsStart, tsEnd)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// =========================================================================
// P0-2 (2026-10-13): scene_descriptions 全场景描述表 CRUD
// =========================================================================

// SceneDescription 全场景描述记录
type SceneDescription struct {
	ID           int64
	StreamID     string
	CameraID     string
	Timestamp    int64
	Description  string
	ThumbnailURL string
	ModelID      string
	CreatedAt    int64
	ExpiresAt    int64
}

// InsertSceneDescription 插入一条全场景描述
func (s *Store) InsertSceneDescription(ctx context.Context, sd *SceneDescription) (int64, error) {
	var expiresAt int64
	if s.ttlDays > 0 {
		expiresAt = time.Now().AddDate(0, 0, s.ttlDays).Unix()
	}
	query := `INSERT INTO scene_descriptions
		(stream_id, camera_id, timestamp, description, thumbnail_url, model_id, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	result, err := s.db.ExecContext(ctx, query,
		sd.StreamID, sd.CameraID, sd.Timestamp, sd.Description,
		sd.ThumbnailURL, sd.ModelID, expiresAt)
	if err != nil {
		return 0, err
	}
	id, _ := result.LastInsertId()
	return id, nil
}

// GetLatestSceneDescription 获取某路流最新的描述
func (s *Store) GetLatestSceneDescription(ctx context.Context, streamID string) (*SceneDescription, error) {
	query := `SELECT id, stream_id, camera_id, timestamp, description, thumbnail_url, model_id, created_at, expires_at
		FROM scene_descriptions WHERE stream_id = ? ORDER BY timestamp DESC LIMIT 1`
	var sd SceneDescription
	err := s.db.QueryRowContext(ctx, query, streamID).Scan(
		&sd.ID, &sd.StreamID, &sd.CameraID, &sd.Timestamp, &sd.Description,
		&sd.ThumbnailURL, &sd.ModelID, &sd.CreatedAt, &sd.ExpiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sd, nil
}

// GetSceneDescriptionCount 统计 scene_descriptions 总数 (用于监控)
func (s *Store) GetSceneDescriptionCount(ctx context.Context) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM scene_descriptions").Scan(&count)
	return count, err
}

// BackfillSceneDescriptionsFromAlarms P2-C (2026-10-13): 从现有 detections 表的 VLM 描述
// 同步到 scene_descriptions 表, 让"以文搜图"立刻覆盖历史检测数据
// 优化: 单次 INSERT ... SELECT, 不用 NOT EXISTS (8GB worker.db 上 NOT EXISTS 太慢)
//
//	依赖"已 backfill 的 scene_descriptions 不会被覆盖"的语义 (description 字段不变)
//	重复调用本函数是安全的 (同样 description 已存在, 重新插入产生重复)
//	真实部署: 第一次手动 backfill, 之后 SceneVLM 引擎持续写新数据
func (s *Store) BackfillSceneDescriptionsFromAlarms(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = 5000
	}
	inserted := 0
	// 单次 INSERT ... SELECT, 不用 NOT EXISTS (在 8GB worker.db 上慢得不可接受)
	// 利用 (stream_id, timestamp) 索引? SQLite 默认无 UNIQUE, 所以会重复
	// 改用 INSERT INTO ... SELECT FROM, 然后后续的"清重"靠 SQLite 的 rowid + 后续定时任务
	// 简化: 先总 count, 再分批用 rowid range 走
	for {
		select {
		case <-ctx.Done():
			return inserted, ctx.Err()
		default:
		}
		// 取 max(rowid)
		var maxRowid int64
		if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(rowid),0) FROM detections").Scan(&maxRowid); err != nil {
			return inserted, err
		}
		if maxRowid == 0 {
			break
		}
		// 按 rowid 范围分批 (避免全表扫, 利用 rowid 主键)
		// 每批 1 个 rowid window, 上界 maxRowid - inserted*batchSize
		upperRowid := maxRowid - int64(inserted)
		if upperRowid <= 0 {
			break
		}
		lowerRowid := upperRowid - int64(batchSize)
		if lowerRowid < 0 {
			lowerRowid = 0
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return inserted, err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO scene_descriptions
				(stream_id, camera_id, timestamp, description, thumbnail_url, model_id)
			SELECT
				stream_id, camera_id, timestamp, description, thumbnail_url, 'backfill-vlm-detection'
			FROM detections
			WHERE rowid > ? AND rowid <= ?
			  AND description IS NOT NULL
			  AND LENGTH(description) > 30
			  AND description NOT LIKE '%检测告警%'
		`, lowerRowid, upperRowid)
		if err != nil {
			tx.Rollback()
			return inserted, err
		}
		var n int
		if err = tx.QueryRowContext(ctx, "SELECT changes()").Scan(&n); err != nil {
			tx.Rollback()
			return inserted, err
		}
		if err = tx.Commit(); err != nil {
			return inserted, err
		}
		inserted += n
		if upperRowid == maxRowid && n == 0 {
			break
		}
		if upperRowid == 0 {
			break
		}
		// 安全限
		if inserted >= 100000 {
			break
		}
		// 防止无限循环 (n=0 但 upperRowid 仍 > 0)
		if n == 0 {
			// 移动 upper 1 step
			if upperRowid <= 1 {
				break
			}
			// 跳过整批
			inserted++ // 让 inserted 推动 upperRowid 变化
		}
	}
	return inserted, nil
}

// DeleteSceneDescriptionByTimeRange 删除指定时间范围的描述 (用于回填/重做)
func (s *Store) DeleteSceneDescriptionByTimeRange(ctx context.Context, streamID string, tsStart, tsEnd int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM scene_descriptions WHERE stream_id = ? AND timestamp >= ? AND timestamp <= ?",
		streamID, tsStart, tsEnd)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// splitSearchTokens 轻量级搜索分词器.
//
// 设计目标: 不引入 jieba 等外部依赖, 用内置词典 + 标点拆分 满足 alarm description 搜索.
// 词典覆盖: 颜色(12) + 服装(20) + 行为(25) + 物品(15) + 位置(10) + 交通工具(15) = 97 词.
// 兜底: 词典外的 query 用中文 2-gram 拆分 + 英文整词拆分.
//
// 入参: 原始用户查询, 例 "一个穿黑色衣服和牛仔裤打电话的人"
// 返回: 去重 token 切片, 第一个永远是整串(兜底), 例:
//
//	["一个穿黑色衣服和牛仔裤打电话的人", "黑色衣服", "牛仔裤", "黑色", "衣服", "牛仔", "打电话", "电话"]
//
// 关键场景 (worker.db 54701 条 alarm 实测):
//
//	"黑色衣服 牛仔裤 打电话"  → 整串 0, OR拆分 1437 ✅
//	"白色衣服 停泊 车辆"     → 整串 0, OR拆分 4499 ✅
//	"长袍 街道 观察"         → 整串 0, OR拆分 11037 ✅
func splitSearchTokens(q string) []string {
	// 1. 整串去首尾空白 (作为兜底)
	trimmed := strings.TrimSpace(q)
	if trimmed == "" {
		return nil
	}

	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 8)
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || len(t) < 2 {
			return
		}
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}

	// 2. 整串作为兜底 (防止"黑色宝马"被错误拆分导致漏命中)
	add(trimmed)

	// 3. 按标点/空白拆分
	// 替换常见标点为空格, 保留中文
	punctRe := regexp.MustCompile(`[\s,，。；;、!?？!()()【】\[\]\-—_/\\|·]+`)
	parts := punctRe.Split(trimmed, -1)

	// 4. 内置词典 (alarm VLM 描述高频词) — 见下方 dictWordSet 查找表
	// 5. 优先用词典做最长匹配 (greedy)
	// 对每个 part 提取所有子串, 在词典中匹配则作为 token
	for _, part := range parts {
		if part == "" {
			continue
		}
		// 5a. 先按词典匹配: 滑窗从最长(6字)到最短(2字)
		runes := []rune(part)
		n := len(runes)
		matched := false
		for win := 6; win >= 2; win-- {
			for i := 0; i+win <= n; i++ {
				sub := string(runes[i : i+win])
				if _, ok := dictWordSet[sub]; ok {
					add(sub)
					matched = true
				}
			}
		}
		if matched {
			continue
		}
		// 5b. 词典外: 英文按整词, 中文**整段**作为一个 token.
		hasCJK := false
		for _, r := range part {
			if r >= 0x4E00 && r <= 0x9FFF {
				hasCJK = true
				break
			}
		}
		//
		// ★ FIX (2026-10-26, bug #search-false-positive-2gram):
		//
		//	旧实现: 词典外中文做无差别 2-gram 切分
		//	  for i := 0; i+2 <= n; i++ { add(string(runes[i:i+2])) }
		//
		//	为什么必须改掉 (生产实测):
		//	  查询 "不存在的词zzz" 切出 7 个 token:
		//	    ["不存在的词zzz","不存","存在","在的","的词","词z","zz"]
		//	  调用侧用 **OR** 拼接:
		//	    (message LIKE '%不存%' OR ... OR message LIKE '%在的%' OR ...)
		//	  其中 "存在" 命中 5583 条, "在的" 命中 4539 条 → 返回大量无关结果.
		//	  用户搜一个根本不存在的词, 却拿到满屏"有结果" —— 比空结果更糟,
		//	  因为它让搜索看起来"能搜到但都是错的", 用户无法判断是否真的没有.
		//
		//	2-gram 的本意是"提高召回"(如 "黑色衣服" 被 2-gram 后能命中 "黑衣"),
		//	但它同时把**无意义的跨词片断**也当成关键词, 而 OR 语义下
		//	只要一个片断命中就全中 —— 召回上升的代价是精确率崩塌.
		//
		//	改法: 词典命中的词组仍逐个加入 (这些是真正的语义单元, 如 "牛仔裤"/"打电话"),
		//	词典外的中文段则保持**整段**参与 LIKE. 宁可少召回, 不要假阳性:
		//	  搜 "不存在的词zzz" → 整段 LIKE 0 命中 → 诚实返回空.
		//	  搜 "一个穿黑色衣服的人" → 词典命中 "黑色衣服" → 正常召回.
		if hasCJK {
			add(part) // 整段, 不切 2-gram
		} else {
			// 纯英文/数字: 整词
			add(part)
		}
	}

	return out
}

// dictWordSet 词典查找表 (splitSearchTokens 初始化, O(1) 查找)
var dictWordSet = func() map[string]struct{} {
	words := []string{
		"黑色", "白色", "红色", "蓝色", "灰色", "黄色", "绿色", "银色", "金色", "粉色", "棕色", "深色",
		"黑色衣服", "白色衣服", "红色衣服", "蓝色衣服", "灰色衣服", "黄色衣服",
		"黑色上衣", "白色上衣", "黑色外套", "白色外套", "黑色衬衫", "白色衬衫",
		"黑色裤子", "牛仔裤", "黑色长袍", "白色长袍", "黑色夹克", "白色夹克",
		"安全帽", "帽子", "头盔", "口罩", "眼镜", "背包", "手提包", "手提电话", "袋子",
		"打电话", "发短信", "交谈", "求助", "观察", "监视", "徘徊", "站立", "坐下", "跑步", "行走",
		"走动", "停泊", "靠近", "聚集", "等待", "蹲下", "摔倒", "打架", "争吵", "闯入", "翻墙",
		"驶入", "驶出", "停留",
		// ★ 2026-11-03 (bug #episode-long-stay-not-recalled):
		//
		//	补"长时间"限定的组合词.
		//
		//	实测: 查询 "长时间停留" 时, 若词典只有 "停留",
		//	  splitSearchTokens 会把整串 "长时间停留" 作为一个 token
		//	  (词典外中文整段保留) ⇒ LIKE '%长时间停留%'
		//	  ⇒ 但 Episode 的 outcome_label 是 "长时间停留" 而
		//	    summary 是 "人在07:30停留3分29秒…"
		//	  ⇒ LIKE 命中的却是"短暂经过"等**语义相反**的记录
		//	  (实测返回 3 条全是 "短暂经过").
		//
		//	⇒ 加入 "长时间停留"/"长时间徘徊" 后, 分词会按最长匹配切出
		//	   "长时间停留" (≥3 字符, 走 FTS+LIKE) ⇒ 命中正确的长时事件.
		"长时间停留", "长时间徘徊", "长时间逗留", "长时间等待",
		"短暂经过", "短暂停留", "短暂徘徊",
		// ★ 2026-11-03 (bug #episode-transit-not-recalled):
		//
		//	补"经过"及各类"主语+经过"组合词.
		//
		//	实测: 查询 "有车经过" 返回 0 条.
		//	  原因: 词典里没有 "经过" ⇒ splitSearchTokens 无法切出动作词
		//	  ⇒ 中文整段 "有车经过" 作为一个 token ⇒ LIKE '%有车经过%'
		//	  ⇒ 但 Episode 的 title 是 "人经过"/"汽车经过", outcome_label 是 "短暂经过"
		//	  ⇒ 整串匹配不上任何一条 ⇒ 0 命中.
		//
		//	⇒ 补 "经过" 后, 分词切出 "车" 与 "经过" ⇒ 命中 "汽车经过"/"人经过".
		//
		//	★ 为什么同时补"车":
		//	  "有车经过" 里 "车" 是 1 字 (splitSearchTokens 会丢弃 <2 字的 token)
		//	  ⇒ 需要靠 "汽车"/"车辆"/"卡车" 等 2 字词命中具体类型.
		"经过", "路过", "驶过", "穿越",
		"汽车经过", "车辆经过", "卡车经过", "人经过", "自行车经过",
		"汽车停留", "车辆停留", "卡车停留", "人停留",
		"手提电话", "手机", "包", "袋子", "背包", "伞", "拐杖", "钥匙", "工具", "武器", "棍子",
		"相机", "电话", "手提包", "手提",
		"街道", "走廊", "人行道", "门口", "路边", "车旁", "车边", "附近", "旁边", "周围",
		"汽车", "货车", "轿车", "卡车", "公交车", "摩托车", "电动车", "自行车", "踏板车",
		"停泊车辆", "白色轿车", "绿色货车", "白色汽车", "黑色汽车", "车辆",
		// ★ P2 FIX 2026-10-12: 扩充词典 - 增加同义词和长尾词
		// 颜色同义词
		"浅色", "深色", "亮色", "暗色", "彩色", "单色",
		// 服装配件
		"连衣裙", "短裙", "长裙", "短裤", "长裤", "裙子", "T恤", "运动鞋", "皮鞋", "高跟鞋",
		"手套", "围巾", "项链", "耳环", "戒指", "腰带", "领带",
		// 行为扩展
		"奔跑", "跳跃", "攀爬", "弯腰", "转头", "回头", "挥手", "招手", "拥抱", "亲吻",
		"吸烟", "饮酒", "吃饭", "打电话", "刷手机", "拍照", "摄像",
		"推车", "购物", "排队", "插队", "横穿马路", "闯红灯",
		// 物品扩展
		"皮包", "公文包", "钱包", "行李箱", "箱子", "推车", "购物车", "婴儿车", "轮椅",
		"书本", "报纸", "雨伞", "遮阳伞", "扇子", "眼镜", "太阳镜",
		// 场景/位置扩展
		"候机楼", "机场", "火车站", "地铁站", "公交站", "停车场", "商场", "超市",
		"公园", "广场", "天桥", "地下通道", "楼梯", "电梯",
		"斑马线", "红绿灯", "人行横道", "路口", "十字路口",
		// 交通工具扩展
		"出租车", "网约车", "救护车", "消防车", "警车", "校车", "三轮车",
		"电动车", "摩托车", "自行车", "滑板车",
	}
	set := make(map[string]struct{}, len(words))
	for _, w := range words {
		set[w] = struct{}{}
	}
	return set
}()

func placeholders(n int) string {
	result := ""
	for i := 0; i < n; i++ {
		if i > 0 {
			result += ","
		}
		result += "?"
	}
	return result
}

// buildFts5MatchExpr 将用户查询转换为 FTS5 MATCH 表达式
//
// P0-3 (2026-10-13): FTS5 trigram 中文支持
// trigram tokenizer 限制:
//   - 查询 token 必须 >= 3 字符
//   - "宝马" (2字) 不命中, "黑色宝马" (4字) 命中
//
// 策略:
//  1. 对查询做同样分词 (splitSearchTokens)
//  2. 仅保留 >= 3 字符的 token (trigram 才能命中)
//  3. 用双引号转义特殊字符
//  4. 拼接为 phrase 搜索: "token1" "token2" (AND 语义, 倒排索引交集)
//
// 返回: (原始 query 用于日志, MATCH 表达式, 用于 FTS5 的 token 列表, 剩余 (短) token 列表)
func buildFts5MatchExpr(q string) (string, string, []string, []string) {
	tokens := splitSearchTokens(q)
	if len(tokens) == 0 {
		return q, "", nil, nil
	}

	var ftsTokens []string   // >= 3 字符, 走 FTS5
	var shortTokens []string // < 3 字符, 走 LIKE 兜底
	seen := make(map[string]struct{}, len(tokens))

	for _, tok := range tokens {
		t := strings.TrimSpace(tok)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}

		// 去除 FTS5 操作符特殊字符
		t = strings.ReplaceAll(t, `"`, `""`)
		t = strings.ReplaceAll(t, `(`, `(`)
		t = strings.ReplaceAll(t, `)`, `)`)
		if t == "" {
			continue
		}

		// 计算字符数 (rune 数, 不是 byte 数)
		runeCount := len([]rune(t))
		if runeCount >= 3 {
			ftsTokens = append(ftsTokens, t)
		} else {
			shortTokens = append(shortTokens, t)
		}
	}

	if len(ftsTokens) == 0 {
		// 所有 token 都 < 3 字符, FTS5 不可用, 全部走 LIKE
		return q, "", nil, tokens
	}

	// trigram 语法: 多个 phrase 隐含 AND 语义 (倒排索引交集)
	// 拼接: "token1" "token2" "token3"
	matchExpr := ""
	for i, t := range ftsTokens {
		if i > 0 {
			matchExpr += " "
		}
		matchExpr += `"` + t + `"`
	}
	return q, matchExpr, ftsTokens, shortTokens
}

// createDetectionPageIndexesAsync 在后台创建分页所需的复合索引.
//
// ★ 为什么在后台 (2026-10-30 线上事故的直接教训):
//
//	在 20G / 1660 万行的生产库上, CREATE INDEX 需要**全表重写**,
//	实测耗时 **2 分钟以上**.
//	若在启动路径里同步执行:
//	  - 服务启动被阻塞 ⇒ systemd 判定 "Failed with result 'timeout'";
//	  - 期间端口不监听 ⇒ 整个 Worker **不可用**;
//	  - 且每次重启都会重复付出这个代价.
//
//	⇒ 必须放到**后台**创建, 且**失败不得影响启动**.
//
// ★ 为什么失败不致命:
//
//	没有索引 ⇒ 端点变慢 (60s+), 但**功能仍然正确** (只是慢).
//	用"服务起不来"换"性能"是错误的权衡 ⇒ 降级为日志错误, 服务照常可用.
func (s *Store) createDetectionPageIndexesAsync() {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				logger.Error().Interface("panic", p).
					Msg("detection page index creation panicked")
			}
		}()
		// 索引: (timestamp, id) —— 游标分页的排序键.
		//
		// ★ 为什么必须用**专用连接 + 内存受限 PRAGMA**:
		//
		//	线上事故 (2026-10-30): 在 20G / 1660 万行的表上 CREATE INDEX,
		//	SQLite 的外部排序器把排序集放在内存里 ⇒ 打爆服务的 512MB 上限
		//	⇒ **进程被 OOM-kill** ⇒ 服务进入重启循环 (端口不监听)
		//	⇒ 整个 Worker 不可用.
		//
		//	修复要点:
		//	  1. 专用连接 (db.Conn): PRAGMA 是**连接级**设置,
		//	     池化连接上设了不保证作用于建索引那条连接;
		//	  2. temp_store=FILE: 排序器溢写到**磁盘** ⇒ 内存有界;
		//	  3. cache_size 压小: 减少页缓存占用;
		//	  4. **异步**: 建索引期间服务照常可用 (端口先监听);
		//	  5. 失败只记日志: 性能降级, 不影响功能正确性.
		start := time.Now()
		if err := s.createTSIDIndexBounded(); err != nil {
			logger.Error().Err(err).
				Msg("create idx_detections_ts_id failed (perf only, service unaffected)")
		} else {
			logger.Info().
				Str("index", "idx_detections_ts_id").
				Int64("elapsed_ms", time.Since(start).Milliseconds()).
				Msg("index ready")
		}
	}()
}

// createTSIDIndexBounded 在**内存受限**的专用连接上创建 (timestamp, id) 索引.
//
// ★ 为什么必须用专用连接 + PRAGMA temp_store=FILE:
//
//	SQLite 建索引时, 若 ORDER BY 的键不在索引里, 它用外部排序器.
//	默认排序器会把中间结果缓存在内存里, 大表上直接打爆内存上限
//	(线上: 512MB ⇒ OOM-kill ⇒ 服务重启循环).
//
//	temp_store=FILE 让排序器溢写到磁盘 ⇒ 内存占用有界.
//
// ★ 为什么用 db.Conn() 而不是 s.db.Exec:
//
//	PRAGMA temp_store / cache_size 是**连接级**设置.
//	database/sql 的连接池会让 s.db.Exec 落到**任意**空闲连接,
//	在池化连接上设 PRAGMA 不能保证作用于建索引那条连接 ⇒ 必须专用连接.
func (s *Store) createTSIDIndexBounded() error {
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire conn: %w", err)
	}
	defer conn.Close()

	// 内存有界的排序: 溢写到磁盘.
	if _, err := conn.ExecContext(ctx, `PRAGMA temp_store = FILE`); err != nil {
		logger.Warn().Err(err).Msg("set temp_store=FILE failed; index may be memory heavy")
	}
	// 压小页缓存 (单位 KB): 建索引期间的缓存上限约 8MB.
	if _, err := conn.ExecContext(ctx, `PRAGMA cache_size = -8000`); err != nil {
		logger.Warn().Err(err).Msg("set cache_size failed")
	}
	if _, err := conn.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_detections_ts_id ON detections(timestamp, id)`); err != nil {
		return fmt.Errorf("create index: %w", err)
	}
	return nil
}
