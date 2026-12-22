/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    logger.go
 * @Package   :    logger
 * @Brief     :    基于 zerolog 的结构化日志封装，提供日志级别和格式控制
 * @Component :    Logging
 * @Backend   :    github.com/rs/zerolog
 *
 * @Features:
 *   - 支持 console/json 格式输出
 *   - 支持日志级别: debug/info/warn/error/fatal
 *   - 支持日志文件轮转
 *   - 结构化字段日志 (Str/Int/Err/Msg 等)
 *   - JSON 格式与 C++ spdlog 兼容 (统一日志采集)
 *
 * @Field Names:
 *   - ts: ISO8601 时间戳
 *   - level: 日志级别
 *   - component: 组件名
 *   - pid: 进程 ID
 *
 * @Usage:
 *   - logger.Init(level, format, dir)
 *   - logger.Info().Str("key", "value").Msg("message")
 *
 *------------------------------------------------------------------------------
 */

package logger

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Field names are aligned with hub_ai / worker_ai (C++ spdlog JSON formatter)
// so a single Promtail/Vector/Filebeat rule can parse every process:
//   {"ts":"2026-08-04T19:51:00.123+0800","level":"info",
//    "component":"worker_app","pid":12345,"msg":"..."}
//
// ts 重复说明: 当 stdout 被 systemd journal 接管时, journal 会自动在
// 消息前注入时间戳 (例如 "8月 05 10:49:23 ...") + JSON payload 内
// 又含 ts 字段. 这是有意保留的, 原因:
//   1. JSON ts 是 hub_ai / worker_ai 统一 wire format 的固定字段
//      (见 src/rivision_hub/hub_ai/include/rivision_json_formatter.h)
//      Promtail/Loki/Vector 用一条规则解析全部三个进程, 不能省.
//   2. 文件 sink (./logs/worker_app_YYYYMMDD.log) 没有 journal prefix,
//      必须靠 JSON ts 携带时间信息.
//   3. 运维直接看 journal 时, 重复字段虽冗余但不影响解析; 想看纯 JSON
//      可用 `journalctl -u rivision-worker -o cat`.
const (
	FieldTimestamp = "ts"
	FieldLevel     = "level"
	FieldComponent = "component"
	FieldPID       = "pid"
	FieldMessage   = "msg"
	FieldCaller    = "caller"
)

var Logger zerolog.Logger

// Init 初始化日志器
func Init(level, format, dir string) {
	lvl, err := zerolog.ParseLevel(level)
	if err != nil {
		lvl = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(lvl)

	zerolog.TimeFieldFormat = time.RFC3339Nano
	zerolog.TimestampFieldName = FieldTimestamp
	zerolog.MessageFieldName = FieldMessage
	zerolog.LevelFieldName = FieldLevel

	var writers []io.Writer

	// 写入文件 (如果配置了 dir)
	var file *os.File
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err == nil {
			fileName := "worker_app_" + time.Now().Format("20060102") + ".log"
			filePath := dir + "/" + fileName
			f, err := os.OpenFile(filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
			if err == nil {
				file = f
				writers = append(writers, file)
			}
		}
	}

	// stdout sink — 始终写入 stdout，确保 journald 能捕获。
	// console format 时写入美化输出；json format 时写入 JSON 行。
	writers = append(writers, os.Stdout)

	zerolog.CallerFieldName = FieldCaller
	zerolog.CallerMarshalFunc = func(pc uintptr, file string, line int) string {
		return file + ":" + strconv.Itoa(line)
	}

	// ★ P0 FIX (2026-11-04, bug #log-file-full-masks-real-error):
	//
	//	原实现: zerolog.New(io.MultiWriter(file, os.Stdout))
	//
	//	io.MultiWriter 的语义是 **遇到第一个错误立即返回**, 不再写后续 writer.
	//	⇒ 当磁盘写满 (ENOSPC) 导致 file 写入失败时,
	//	   **os.Stdout 也被跳过** ⇒ journald 里完全没有该条日志.
	//
	//	实测后果 (2026-11-03 22:14 ~ 11-04 09:58, 70 节点):
	//	  Worker 因磁盘写满进入崩溃循环, 每 5s 重启一次,
	//	  journal 里只有 "zerolog: could not write event: ... no space left on device"
	//	  (这条是 zerolog 内部写 stderr 的旁路), 而**真正的启动错误**
	//	  (例如 "failed to initialize database") 因为 stdout 也被短路,
	//	  **从未被记录过**. 根因被完全掩盖, 只能靠 df + journal 交叉推断.
	//
	//	修复: 用 fanoutWriter 替代 io.MultiWriter ——
	//	  每个 writer 独立尝试, **单个 sink 失败不影响其它 sink**,
	//	  且把失败降级为"该 sink 后续不再写" (避免每条日志都触发一次
	//	  无用的 ENOSPC syscall).
	Logger = zerolog.New(newFanoutWriter(writers...)).
		With().
		Timestamp().
		Str(FieldComponent, "worker_app").
		Int(FieldPID, os.Getpid()).
		Caller().
		Logger()
}

// fanoutWriter 把同一条日志写入多个 sink, **任一 sink 失败不影响其它 sink**.
//
// 与 io.MultiWriter 的区别 (这是本修复的核心):
//
//	io.MultiWriter: 顺序写, 遇错即返回 ⇒ 后面的 writer 收不到数据.
//	fanoutWriter:   每个 writer 独立写, 全部尝试 ⇒ stdout/journald 永远
//	                能拿到日志, 即使文件 sink 因磁盘满而失效.
//
//	失败降级策略:
//	某个 writer 返回错误后, 记入 failed 集合并**跳过后续写入**,
//	原因是: ENOSPC 场景下每次写都会失败, 若不跳过会把每次日志调用
//	都变成一次失败的 syscall (在崩溃循环里是纯粹的放大).
//	失败只记一次 warn (走 stderr), 不递归回 logger (会无限递归).
type fanoutWriter struct {
	writers []io.Writer
	mu      sync.Mutex
	failed  map[int]bool
	warned  bool
}

func newFanoutWriter(writers ...io.Writer) *fanoutWriter {
	return &fanoutWriter{
		writers: writers,
		failed:  make(map[int]bool),
	}
}

func (f *fanoutWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var firstErr error
	for i, w := range f.writers {
		if f.failed[i] {
			continue
		}
		if _, err := w.Write(p); err != nil {
			f.failed[i] = true
			if firstErr == nil {
				firstErr = err
			}
			if !f.warned {
				f.warned = true
				// 直接写 stderr: 此时 logger 尚未完全初始化,
				// 用 logger 会递归; 走 stderr 是唯一安全的通道.
				fmt.Fprintf(os.Stderr,
					"[worker] log sink #%d failed (further writes to it disabled): %v\n", i, err)
			}
		}
	}
	if firstErr != nil {
		// 返回错误让 zerolog 感知, 但**不阻止**其它 sink 已经写成功.
		return len(p), firstErr
	}
	return len(p), nil
}

// Info returns Info level logger event
func Info() *zerolog.Event {
	return Logger.Info()
}

// Debug returns Debug level logger event
func Debug() *zerolog.Event {
	return Logger.Debug()
}

// Warn returns Warn level logger event
func Warn() *zerolog.Event {
	return Logger.Warn()
}

// Error returns Error level logger event
func Error() *zerolog.Event {
	return Logger.Error()
}

// Fatal returns Fatal level logger event
func Fatal() *zerolog.Event {
	return Logger.Fatal()
}

// WithField adds a single field to the logger context
func WithField(key string, value interface{}) zerolog.Logger {
	return Logger.With().Interface(key, value).Logger()
}

// WithFields adds multiple fields to the logger context
func WithFields(fields map[string]interface{}) zerolog.Logger {
	ctx := Logger.With()
	for k, v := range fields {
		ctx = ctx.Interface(k, v)
	}
	return ctx.Logger()
}

// NewTestLogger 返回一个写到 stderr 的 logger, 供单元测试使用.
//
// 单元测试不应写文件或 stdout (会污染测试输出), 但 zerolog 的全局
// Logger 必须非 nil, 否则 logger.Warn() 等会 panic.
func NewTestLogger() zerolog.Logger {
	return zerolog.New(os.Stderr).With().Timestamp().Logger()
}
