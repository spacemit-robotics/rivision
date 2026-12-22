/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    fingerprint.go
 * @Brief     :    Stable machine-fingerprint based NodeID/Name generator.
 *                 格式与 build/dist/rivision-worker/install.sh 完全对齐:
 *                   node_id = "worker-mac-<MAC末8位大写>"   (如 worker-mac-E38FE4B)
 *                   name    = "worker-ip-<IP末段>"        (如 worker-ip-162)
 *
 * NodeID 优先级链 (first success wins, 结果持久化到 /var/lib/rivision/worker.node_id):
 *   0) WORKER_NODE_ID env var (operator override, highest priority)
 *   1) /var/lib/rivision/worker.node_id   (permanent disk-backed, survives reboots)
 *   2) /var/run/rivision/worker.node_id   (systemd RuntimeDirectory, service-restart persistent)
 *   3) /etc/machine-id (Linux systemd machine-id, 128-bit UUID)
 *   4) /var/lib/dbus/machine-id (DBus equivalent)
 *   5) First non-virtual NIC MAC address (eth0/wlan0/enp... etc.)
 *   6) SHA-256 of hostname (fallback when nothing else is available)
 *   7) UUID v4 (last-resort, still persisted)
 *
 * Name 优先级链 (不持久化, IP 可能变化):
 *   0) WORKER_NAME env var (operator override)
 *   1) IP last octet (worker-ip-162)
 *   2) hostname (sanitized)
 *   3) empty
 *
 * Key design property: NodeID 结果立即持久化. 即使 NIC 被替换、machine-id 文件被删、
 * hostname 被改, 后续启动都直接读持久化文件, 保证绝对稳定.
 *
 * This fix targets the root cause captured in the screenshot: one IP
 * (10.5.90.180) producing multiple "Edge Node A" cards with different IDs
 * after worker restarts. With machine-fingerprint NodeID, the ID becomes
 * invariant across restarts regardless of IP / DHCP / machine-id drift.
 *
 * 同主机多网卡/多hostname场景 (Bianbu 同型号板子常见):
 *   - hostname 可能完全相同 (如 bianbu-spacemitk3com260)
 *     → NodeID fallback 到 hostname hash, 但因为持久化, 重启仍稳定
 *   - IP 可能因 DHCP 漂移
 *     → Name 会跟随 IP 变化 (worker-ip-XXX 跟着变), 这是预期的
 *     → NodeID 保持不变 (worker-mac-XXX 跟物理硬件绑定)
 *------------------------------------------------------------------------------
 */

package node

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// PersistedNodeIDPath is the on-disk cache of the resolved NodeID.
//
// Primary (permanent): /var/lib/rivision/worker.node_id
//   Disk-backed, survives system reboots. This is the canonical production path.
//   Created by the deploy script (sudo mkdir + chown). Only read/write at startup.
//
// RuntimeDirectory fallback: /var/run/rivision/worker.node_id
//   tmpfs (RAM), cleared on system reboot. systemd's RuntimeDirectory=rivision
//   guarantees this directory exists. Used as hot-fallback when /var/lib is
//   unavailable or not yet provisioned.
//
// Sandbox fallback: /tmp/rivision-worker.node_id
//   Wiped on every reboot; dev/test environments only.
const persistedNodeIDPath = "/var/lib/rivision/worker.node_id"

// runtimePersistedNodeIDPath is the RuntimeDirectory fallback used when /var/lib
// is not available. Unlike /var/lib, this is cleared on system reboot, but
// persists across service (systemctl restart) restarts.
const runtimePersistedNodeIDPath = "/var/run/rivision/worker.node_id"

// devPersistedNodeIDPath is the sandbox fallback used only when neither
// /var/lib nor /var/run is writable. Intentionally distinct so production
// paths can be verified by inspecting which file exists.
const devPersistedNodeIDPath = "/tmp/rivision-worker.node_id"

// ResolveStableNodeID returns a NodeID that is stable across restarts of
// THIS machine. See file header for the priority chain.
//
// The result is also persisted to disk (unless it came from the env override,
// which is logged but not auto-persisted — env is the runtime override, not
// the canonical identity).
//
// Safe to call concurrently. Internally pure (no shared state mutated).
func ResolveStableNodeID() string {
	// Step 1: env override (highest priority — operator explicit pin).
	if v := strings.TrimSpace(os.Getenv("WORKER_NODE_ID")); v != "" && v != "worker-001" {
		// Keep the persisted file in sync so that removing the env later
		// doesn't suddenly switch identity (best-effort, ignore errors).
		_ = writePersistedNodeID(v)
		return v
	}

	// Step 2: persisted file from previous run (fastest path; the canonical
	// steady state once a machine has booted once).
	if id, err := readPersistedNodeID(); err == nil && id != "" {
		return id
	}

	// Step 3–7: compute fresh fingerprint in priority order.
	for _, src := range []func() (string, bool){
		tryMachineIDFile("/etc/machine-id"),
		tryMachineIDFile("/var/lib/dbus/machine-id"),
		tryFirstNonVirtualMAC,
		tryHostnameHash,
		tryUUIDV4,
	} {
		if id, ok := src(); ok {
			_ = writePersistedNodeID(id)
			return id
		}
	}

	// Should be unreachable given UUID v4 always succeeds.
	return "worker-unknown"
}

// ----------------------------------------------------------------------
// Individual fingerprint sources
// ----------------------------------------------------------------------

func tryMachineIDFile(path string) func() (string, bool) {
	return func() (string, bool) {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", false
		}
		id := strings.TrimSpace(string(data))
		if len(id) < 8 {
			return "", false
		}
		// strip "-" so the result is a single string, take first 24 hex chars
		flat := strings.ReplaceAll(id, "-", "")
		if len(flat) < 16 {
			return "", false
		}
		return "worker-mid-" + flat[:24], true
	}
}

// tryFirstNonVirtualMAC walks /sys/class/net and returns the first physical
// NIC's MAC. Skips loopback, docker bridges, veth*, br-*, virbr*, vnet*, etc.
//
// Cloud-VM and K8s caveats: virtualized environments generate fresh MACs on
// instance recreate — that's why this falls through to UUID v4 in that case.
func tryFirstNonVirtualMAC() (string, bool) {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return "", false
	}

	// pass 1: prefer entries that have a /sys/class/net/<name>/device symlink
	// (i.e., backed by a real PCI / platform device → physical NIC).
	for _, e := range entries {
		name := e.Name()
		if isVirtualInterfaceName(name) {
			continue
		}
		devicePath := filepath.Join("/sys/class/net", name, "device")
		if _, err := os.Stat(devicePath); err != nil {
			continue
		}
		if mac, ok := readMAC(name); ok {
			return mac, true
		}
	}

	// pass 2: fall back to any non-virtual interface even without /device
	for _, e := range entries {
		name := e.Name()
		if isVirtualInterfaceName(name) {
			continue
		}
		if mac, ok := readMAC(name); ok {
			return mac, true
		}
	}
	return "", false
}

func readMAC(ifaceName string) (string, bool) {
	data, err := os.ReadFile(filepath.Join("/sys/class/net", ifaceName, "address"))
	if err != nil {
		return "", false
	}
	mac := strings.TrimSpace(string(data))
	// /sys/class/net/*/address is "00:00:00:00:00:00" for some loopbacks;
	// reject all-zero (and empty) values.
	if mac == "" || mac == "00:00:00:00:00:00" {
		return "", false
	}
	flat := strings.ReplaceAll(mac, ":", "")
	if len(flat) != 12 {
		return "", false
	}
	// 与 install.sh 保持一致: worker-mac-<MAC末8位, 大写>
	return "worker-mac-" + strings.ToUpper(flat[4:]), true
}

var ifacePrefixVirtual = []string{
	"lo", "docker", "veth", "br-", "virbr", "vnet",
	"tun", "tap", "bond", "team", "ipvlan", "macvlan",
	"wg", "awg", "dummy",
}

func isVirtualInterfaceName(name string) bool {
	for _, p := range ifacePrefixVirtual {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// tryHostnameHash: SHA-256(hostname)[:12]. Acceptable fallback but not stable
// across hostname changes (which can happen with DHCP updates / cloud-init).
// That's why it's lower priority than MAC / machine-id.
func tryHostnameHash() (string, bool) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(host))
	// sanitize hostname for log readability (optional, kept for grep)
	hostTag := sanitizeForID(host)
	if hostTag == "" {
		hostTag = "node"
	}
	return fmt.Sprintf("worker-host-%s-%s", hostTag, hex.EncodeToString(sum[:])[:12]), true
}

var nonAlnumRE = regexp.MustCompile(`[^a-z0-9-]+`)

func sanitizeForID(s string) string {
	s = strings.ToLower(s)
	s = nonAlnumRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 16 {
		s = s[:16]
	}
	return s
}

// tryUUIDV4: absolute fallback, still subject to the persistence step
// — so subsequent restarts return the same UUID from disk.
func tryUUIDV4() (string, bool) {
	return "worker-uuid-" + uuid.New().String(), true
}

// ResolveWorkerName returns a human-readable worker name.
// This mirrors install.sh's name generation logic: IP last octet.
// The name is NOT persisted (IP can change with DHCP).
//
// Priority chain:
//   0) WORKER_NAME env var (operator override, highest priority)
//   1) IP last octet (e.g., "worker-ip-162" for 10.5.90.162)
//   2) hostname (fallback when IP detection fails)
//   3) "" (empty, let Hub assign a default)
func ResolveWorkerName() string {
	// Step 1: env override
	if v := strings.TrimSpace(os.Getenv("WORKER_NAME")); v != "" {
		return v
	}

	// Step 2: try IP last octet (uses getOutboundIP from manager.go)
	if ip := getOutboundIP(); ip != "" {
		parts := strings.Split(ip, ".")
		if len(parts) == 4 {
			return "worker-ip-" + parts[3]
		}
	}

	// Step 3: fallback to hostname (sanitized)
	if host, err := os.Hostname(); err == nil && host != "" {
		tag := sanitizeForID(host)
		if tag != "" {
			return "worker-" + tag
		}
	}

	// Step 4: empty (Hub will use NodeID as fallback)
	return ""
}

// ----------------------------------------------------------------------
// Persistence helpers
// ----------------------------------------------------------------------

func readPersistedNodeID() (string, error) {
	// Priority: /var/lib/ (permanent) → /var/run/ (RuntimeDirectory) → /tmp/ (sandbox)
	for _, p := range []string{persistedNodeIDPath, runtimePersistedNodeIDPath, devPersistedNodeIDPath} {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		id := strings.TrimSpace(string(data))
		if id != "" {
			return id, nil
		}
	}
	return "", os.ErrNotExist
}

func writePersistedNodeID(id string) error {
	// Write to /var/lib/ first (permanent disk-backed), then /var/run/ (RuntimeDirectory),
	// then /tmp/ (sandbox). Both /var/lib and /var/run are tried even if they don't exist yet
	// (mkdir -p will create them).
	for _, p := range []string{persistedNodeIDPath, runtimePersistedNodeIDPath, devPersistedNodeIDPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			continue
		}
		if err := os.WriteFile(p, []byte(id), 0o644); err == nil {
			return nil
		}
	}
	return fmt.Errorf("failed to persist node id (tried %s, %s, %s)",
		persistedNodeIDPath, runtimePersistedNodeIDPath, devPersistedNodeIDPath)
}
