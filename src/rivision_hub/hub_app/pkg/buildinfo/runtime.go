/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    runtime.go
 * @Package   :    buildinfo
 * @Brief     :    构建身份的 runtime 辅助 (平台信息).
 *------------------------------------------------------------------------------
 */

package buildinfo

import "runtime"

// runtimeVersion 返回 Go 运行时版本.
func runtimeVersion() string {
	return runtime.Version()
}

// runtimePlatform 返回目标平台 (GOOS/GOARCH).
//
// ★ 为什么单独抽出来:
//
//	把 runtime 的引用收敛到一个文件 ⇒ 其余文件只依赖本包的稳定 API,
//	便于将来替换实现而不影响调用方.
func runtimePlatform() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}
