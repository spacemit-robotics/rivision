/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    source.go
 * @Package   :    source
 * @Brief     :    媒体源抽象接口，定义统一的流接入方式
 * @Component :    Media Source (Interface)
 *
 * @Protocols:
 *   - GB28181 : SIP 控制的 RTP 推送 (Hub 信令，Worker 接收)
 *   - RTSP    : 被动拉流 (摄像头/NVR)
 *   - ONVIF   : ONVIF 设备发现和流 URI 获取
 *   - File/HLS: 预留 (未来扩展)
 *
 * @Interface:
 *   - Start(ctx)     : 启动媒体源
 *   - Stop(ctx)      : 停止媒体源
 *   - LocalURL()     : 返回本地 RTSP URL (vision-taskd 拉流端点)
 *   - IsRunning()     : 运行状态
 *
 * @Factory:
 *   - FromProtocol(): 根据协议类型创建对应的 Source
 *
 * @See Also:
 *   - RTSP: internal/stream/source/rtsp.go
 *   - GB28181: internal/stream/source/gb28181.go
 *------------------------------------------------------------------------------
 */

// Package source provides abstractions for video stream sources.
//
// Source represents an abstract media input that a Worker can accept. Different
// implementations cover the protocols we encounter in the field:
//
//   - GB28181: a SIP-controlled RTP push from a camera/DVR/NVR.  In v2.9+ the
//     Hub does the SIP signaling (it knows about devices and channels) and tells
//     the camera to push RTP PS to a port owned by worker_app.  worker_app then
//     republishes the same RTP packets on its local RTSP endpoint so vision-taskd
//     can consume them via FFmpeg/libav.
//
//   - RTSP/RTSPS: passive pull.  The worker_app is told an RTSP URL (either
//     from a Hub ONVIF discovery result, a static camera config, or a manual
//     operator override) and forwards the media.
//
//   - ONVIF: a thin convenience wrapper that calls ONVIF media.GetStreamUri and
//     falls through to the RTSP source.  The actual discovery is performed on
//     the Hub, where it shares state with GB28181.
//
//   - File/HLS: future; out of scope here.
//
// The package is intentionally narrow.  All the heavy lifting (RTP re-packetisation,
// SDP generation, RTCP, RTP/RTSP wire formats) is delegated to the embedded
// go2rtc binary which is started and monitored by relay.GortsplibRelay.
//
// The Source interface exists so stream.Manager can treat every protocol uniformly
// and so future tests can substitute a fake source that does not require an actual
// camera or network.
package source

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// Type enumerates the supported source kinds.
type Type string

const (
	TypeGB28181 Type = "gb28181"
	TypeRTSP    Type = "rtsp"
	TypeONVIF   Type = "onvif"
	TypeFile    Type = "file" // future
)

// Source is the contract every protocol-specific source must satisfy.
//
// Lifecycle:
//
//	New() returns an un-started Source.  Start() opens network resources
//	(e.g. binds a UDP socket) and performs protocol handshake.  Stop()
//	releases everything.  Start may be called exactly once after New; if
//	you need to restart, construct a new Source.
type Source interface {
	// ID returns the stable identifier used by the manager and by Hub
	// bookkeeping.  It must be unique per worker.
	ID() string

	// Type returns the protocol kind.
	Type() Type

	// LocalURL returns an RTSP URL that lives inside the worker process.
	// After Start() succeeds, clients (vision-taskd, debug tools) can pull
	// media from this URL.
	LocalURL() string

	// Start opens the underlying connection and brings the source into a
	// state where LocalURL serves live frames.  It blocks until either
	// the source is ready or ctx is cancelled.  Implementations must be
	// idempotent w.r.t. an already-started source.
	Start(ctx context.Context) error

	// Stop releases resources.  After Stop returns, Start must not be
	// called again on the same Source.
	Stop(ctx context.Context) error

	// Healthy reports whether the source is currently producing frames.
	// It is consulted by the manager's status reporter.
	Healthy() bool

	// Stats returns a small snapshot of runtime metrics for diagnostics.
	Stats() Stats
}

// Stats is the diagnostic snapshot returned by Source.Stats.
type Stats struct {
	StartedAt   time.Time `json:"started_at"`
	LastFrameAt time.Time `json:"last_frame_at"`
	BytesIn     uint64    `json:"bytes_in"`
	PacketsIn   uint64    `json:"packets_in"`
	Clients     int       `json:"clients"`
	BitrateKbps float64   `json:"bitrate_kbps"`
	LastError   string    `json:"last_error,omitempty"`
}

// ErrAlreadyStarted is returned when Start is called twice on the same source.
var ErrAlreadyStarted = errors.New("source already started")

// ErrNotStarted is returned when Stop is called before Start.
var ErrNotStarted = errors.New("source not started")

// base is a tiny helper embedded by every concrete source to provide the
// book-keeping required by the interface (running flag, started-at, etc.).
type base struct {
	id        string
	typ       Type
	localURL  string
	mu        sync.RWMutex
	running   bool
	startedAt time.Time
	lastErr   string
	bytesIn   uint64
	packetsIn uint64
	clients   int
}

func (b *base) ID() string       { return b.id }
func (b *base) Type() Type       { return b.typ }
func (b *base) LocalURL() string { return b.localURL }
func (b *base) Healthy() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.running && b.lastErr == ""
}

func (b *base) markRunning(localURL string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running = true
	b.startedAt = time.Now()
	b.localURL = localURL
}

func (b *base) markStopped() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running = false
}

func (b *base) recordError(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.lastErr = err.Error()
	}
}

func (b *base) clearError() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastErr = ""
}

func (b *base) addBytes(n uint64) {
	b.mu.Lock()
	b.bytesIn += n
	b.mu.Unlock()
}

func (b *base) addPackets(n uint64) {
	b.mu.Lock()
	b.packetsIn += n
	b.mu.Unlock()
}

func (b *base) setClients(n int) {
	b.mu.Lock()
	b.clients = n
	b.mu.Unlock()
}

// Stats builds a Stats from base state.
func (b *base) Stats() Stats {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var br float64
	if !b.startedAt.IsZero() {
		elapsed := time.Since(b.startedAt).Seconds()
		if elapsed > 0 {
			br = float64(b.bytesIn*8) / elapsed / 1000.0 // kbps
		}
	}
	return Stats{
		StartedAt:   b.startedAt,
		BytesIn:     b.bytesIn,
		PacketsIn:   b.packetsIn,
		Clients:     b.clients,
		BitrateKbps: br,
		LastError:   b.lastErr,
	}
}

// FromProtocol builds a Source descriptor from a protocol string (the value
// found in stream.ReceiveRequest.Protocol).  Returns an error if the protocol
// is unsupported.  This is the entry point used by the manager when a Hub
// calls /streams/receive.
func FromProtocol(id, cameraID, protocol, url string) (Type, error) {
	switch Type(protocol) {
	case TypeGB28181, TypeRTSP, TypeONVIF:
		return Type(protocol), nil
	case "":
		// Empty protocol defaults to RTSP for backwards compatibility
		// with earlier Hub builds that omitted the field.
		l := logger.WithField("camera_id", cameraID)
		l.Warn().
			Str("url", url).
			Msg("ReceiveStream called without protocol; assuming rtsp")
		return TypeRTSP, nil
	default:
		return "", fmt.Errorf("unsupported source protocol: %q", protocol)
	}
}
