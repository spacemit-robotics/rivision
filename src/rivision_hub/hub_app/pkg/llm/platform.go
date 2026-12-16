/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    platform.go
 * @Brief     :    Provides platform/architecture detection helpers for picking the right llama-server binary.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package llm

import (
	"fmt"
	"runtime"
)

// DetectPlatform returns the current platform architecture (e.g. "amd64", "riscv64").
func DetectPlatform() string {
	return runtime.GOARCH
}

// GetPlatformBinaryPath returns the absolute llama-server binary path for the
// current platform architecture.
func GetPlatformBinaryPath(basePath string) string {
	arch := DetectPlatform()
	return fmt.Sprintf("%s/%s/llama-server", basePath, arch)
}

// GetPlatformLibPath returns the platform-specific library directory for the
// current architecture.
func GetPlatformLibPath(basePath string) string {
	arch := DetectPlatform()
	return fmt.Sprintf("%s/%s", basePath, arch)
}

// IsNative reports whether the current process is running on a native (non-riscv64) platform.
func IsNative() bool {
	return runtime.GOARCH != "riscv64"
}

// PlatformInfo captures a summary of the current platform architecture and OS.
type PlatformInfo struct {
	Arch        string `json:"arch"`
	OS          string `json:"os"`
	IsNative    bool   `json:"is_native"`
	Description string `json:"description"`
}

// GetPlatformInfo returns detailed information about the current platform.
func GetPlatformInfo() PlatformInfo {
	arch := runtime.GOARCH
	os := runtime.GOOS

	descriptions := map[string]string{
		"riscv64": "Spacemit K1/K3 NPU processor",
		"arm64":   "ARM64 (Apple Silicon, AWS Graviton, etc.)",
		"amd64":   "x86_64 (Intel/AMD)",
	}

	return PlatformInfo{
		Arch:        arch,
		OS:          os,
		IsNative:    arch != "riscv64",
		Description: descriptions[arch],
	}
}
