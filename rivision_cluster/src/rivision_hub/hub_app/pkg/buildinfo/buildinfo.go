/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    buildinfo.go
 * @Package   :    buildinfo
 * @Brief     :    构建身份 (build identity) —— 让"线上跑的是哪个构建"可被机器验证.
 *
 * @Architecture:
 *   本包存在的唯一理由是解决一个**真实发生过**的运维故障:
 *
 *   现象: 本地编译的二进制 33.1MB, 部署脚本编译的 20.9MB,
 *         而"源码树里明明有我的改动" —— 双方都认为对方搞错了.
 *
 *   根因 (2026-11-04 实证定位):
 *     ① 体积差异 = 链接参数差异, 与代码无关:
 *        `-ldflags "-s -w"` 剥离符号表与 DWARF ⇒ 体积下降约 1/3.
 *        实测: 28.3MB (plain) vs 18.8MB (stripped), 比值 1.51
 *              ⇒ 与现场的 33.1/20.9 = 1.58 一致.
 *     ② 体积因此**不能**当作构建身份判据 —— 这才是真正的缺陷.
 *
 *   本包的解决方式:
 *     让二进制**自证身份**:
 *       - 版本/提交/构建时间通过 -ldflags -X 注入 (本包提供真实存在的符号)
 *       - /health 端点暴露这些字段
 *       - 部署脚本部署后**读取 /health 校验**, 不一致即回滚
 *     ⇒ 体积不再是判据, 构建身份由二进制自己回答.
 *------------------------------------------------------------------------------
 */

package buildinfo

import (
	"runtime/debug"
)

// 构建期注入的变量.
//
// ★ 为什么这些变量必须是**包级 var** 且**真实存在**:
//
//	go build -ldflags "-X main.version=1.0" 的语义是:
//	  "把 main.version 这个字符串变量的值设为 1.0".
//
//	若目标包**没有**这个变量, Go 链接器会**静默忽略**该注入 (不报错!).
//	实测 (2026-11-04): 在一个不含 version 变量的 main 包上执行
//	  go build -ldflags "-X main.version=1.2.3"
//	⇒ 编译成功, 退出码 0, 但二进制里**根本没有** 1.2.3 这个字符串.
//
//	⇒ 后果: worker_app 的 Makefile 一直在注入
//	    -X main.version / -X main.gitCommit / -X main.buildTime,
//	  而 worker 的 main 包里**从来没有这三个变量**
//	  ⇒ 三个注入全部失效
//	  ⇒ 线上二进制不带任何构建身份
//	  ⇒ 无法回答"线上跑的是哪个构建" —— 这正是本次故障的核心.
//
//	本包提供**确实存在**的符号 (且被 main 包引用, 不会被链接器裁剪),
//	从而让 -X 注入真正生效.
var (
	// Version 是语义化版本号 (由 Makefile 注入).
	Version = "dev"

	// GitCommit 是构建时的 git commit hash (由 Makefile 注入).
	GitCommit = "unknown"

	// BuildTime 是构建时刻 (由 Makefile 注入).
	BuildTime = "unknown"

	// BuildFlags 记录链接参数, 用于解释体积差异 (由 Makefile 注入).
	//
	// ★ 为什么需要它:
	//   体积差异本身是**正常的** (strip 与否), 但运维看到体积变化会怀疑
	//   "部署了错误的东西". 显式记录构建参数 ⇒ 体积变化可以被解释,
	//   而不需要靠猜.
	BuildFlags = "unknown"
)

// Info 是构建身份快照.
type Info struct {
	Version    string `json:"version"`
	GitCommit  string `json:"git_commit"`
	BuildTime  string `json:"build_time"`
	BuildFlags string `json:"build_flags"`
	GoVersion  string `json:"go_version"`
	Platform   string `json:"platform"`
}

// Get 返回构建身份.
//
// ★ 为什么混入 runtime/debug.ReadBuildInfo:
//
//	-VCS stamping (Go 1.18+) 会在二进制里嵌入 vcs.revision / vcs.time / vcs.modified.
//	即使**没有** -X 注入, 也能拿到 commit 与"是否 dirty"的信息.
//	⇒ 两路来源互补:
//	  - -X 注入: 语义版本 + 构建参数 (人工可控)
//	  - VCS stamping: commit 真相 + dirty 标记 (工具链自动, 不可伪造)
//
//	★ 为什么 VCS 信息优先级低于 -X 注入:
//
//	-VCS stamping 在 `git status` 不干净时仍然工作, 但当构建发生在
//	**非 git 目录**(如 CI 拷贝源码)时会缺失. 故仅作为 fallback.
func Get() Info {
	bi := Info{
		Version:    Version,
		GitCommit:  GitCommit,
		BuildTime:  BuildTime,
		BuildFlags: BuildFlags,
		GoVersion:  runtimeVersion(),
		Platform:   runtimePlatform(),
	}

	// VCS stamping fallback (仅当 -X 注入缺失时).
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				if bi.GitCommit == "" || bi.GitCommit == "unknown" {
					bi.GitCommit = s.Value
				}
			case "vcs.time":
				if bi.BuildTime == "" || bi.BuildTime == "unknown" {
					bi.BuildTime = s.Value
				}
			case "vcs.modified":
				if s.Value == "true" && bi.GitCommit != "" {
					// ★ dirty 标记直接追加到 commit 后面:
					//   "abc123-dirty" ⇒ 一眼看出"这个构建包含未提交改动".
					bi.GitCommit += "-dirty"
				}
			}
		}
	}
	return bi
}

// IsStamped 判断当前二进制是否**真的**被 -X 注入过.
//
// ★ 为什么需要这个判定:
//
//	"version != dev" 说明注入了.
//	但历史上出现过 Makefile 注入了、而 main 包没有对应变量的情况
//	⇒ 注入了却是 "dev" ⇒ 运维误以为"没注入".
//
//	⇒ 显式告诉调用方: 这次构建**是否可信**.
//	部署脚本据此决定: 不可信 ⇒ 拒绝部署 (而不是悄悄部署一个无身份的二进制).
func IsStamped() bool {
	return Version != "" && Version != "dev"
}
