/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rtsp.go
 * @Package   :    source
 * @Brief     :    RTSP 媒体源，支持 RTSP 拉流和 ONVIF 设备
 * @Component :    Media Source
 *
 * @Protocol:
 *   - 被动拉流模式: vision-taskd 直接从摄像头/NVR 拉取 RTSP 流
 *   - LocalURL 直接返回摄像头 RTSP URL（不经过 go2rtc relay）
 *   - go2rtc 仅用于 GB28181 协议的 PS→RTSP 转换，RTSP/ONVIF 不需要它
 *
 * @Flow:
 *   Camera RTSP → vision-taskd (直接拉流, 不经过 go2rtc)
 *
 * @Note:
 *   - vision-taskd 直接从摄像头 RTSP URL 拉流
 *   - go2rtc relay 仅用于 GB28181 场景的协议转换
 *   - relay 参数保留但 RTSP 模式下不使用（预留扩展：监控/调试）
 *
 * @See Also:
 *   - Source Interface: internal/stream/source/source.go
 *   - GB28181: internal/stream/source/gb28181.go (使用 go2rtc)
 *------------------------------------------------------------------------------
 */

// Package source: RTSP pull source.
//
// For RTSP/ONVIF cameras, vision-taskd pulls directly from the camera RTSP URL.
// go2rtc is NOT involved in this path — it is only used for GB28181 (PS→RTSP
// conversion).  This avoids an unnecessary passthrough relay for protocols
// where the camera already speaks RTSP.
package source

import (
	"context"
	"errors"
	"sync"

	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// RTSPConfig is what the manager hands to NewRTSP.
type RTSPConfig struct {
	ChannelID  string
	CameraID   string
	CameraName string

	// UpstreamURL is the camera RTSP URL vision-taskd will pull from directly.
	// vision-taskd does NOT go through go2rtc for RTSP/ONVIF sources.
	//   e.g. rtsp://user:pass@10.0.0.5:554/Streaming/Channels/101
	//   e.g. rtsp://hub.local:8554/stream/channel-001
	UpstreamURL string

	// LocalRTSPPort is unused for RTSP sources (go2rtc is bypassed).
	// Kept for symmetry with GB28181Config and potential future extensions.
	LocalRTSPPort int

	// Transport is "tcp", "udp", or "auto".  Empty defaults to "auto".
	Transport string

	// OnStarted is an optional callback fired after the source starts.
	OnStarted func(localURL string)
}

// RTSP is the Source implementation for a pull-style RTSP camera.
//
// For RTSP/ONVIF cameras, vision-taskd pulls directly from the camera URL.
// go2rtc relay is NOT used in this path.
type RTSP struct {
	cfg RTSPConfig
	// relay is kept for signature compatibility with manager.go but not used.
	// Reserved for future extensions (e.g. monitoring, debug relay).
	relay RelayClient
	base  base
	mu    sync.Mutex
}

// NewRTSP validates the configuration and returns a Source.
//
// Note: relayCli is kept for symmetry with GB28181 but is not used for
// RTSP sources. It is reserved for future extensions (e.g. monitoring).
func NewRTSP(cfg RTSPConfig, relayCli RelayClient) (*RTSP, error) {
	if cfg.ChannelID == "" {
		return nil, errors.New("rtsp: ChannelID required")
	}
	if cfg.UpstreamURL == "" {
		return nil, errors.New("rtsp: UpstreamURL required")
	}
	if relayCli == nil {
		return nil, errors.New("rtsp: relay client required")
	}

	_ = relayCli // reserved for future extensions

	return &RTSP{
		cfg: cfg,
		base: base{
			id:  "rtsp-" + cfg.ChannelID,
			typ: TypeRTSP,
		},
	}, nil
}

// ID, Type, LocalURL, Healthy, Stats satisfy the Source interface by delegating
// to the embedded base.
func (s *RTSP) ID() string       { return s.base.ID() }
func (s *RTSP) Type() Type       { return s.base.Type() }
func (s *RTSP) LocalURL() string { return s.base.LocalURL() }
func (s *RTSP) Healthy() bool    { return s.base.Healthy() }
func (s *RTSP) Stats() Stats     { return s.base.Stats() }

// Start marks the source as running with the camera RTSP URL as LocalURL.
// vision-taskd pulls directly from the camera — no go2rtc relay needed.
func (s *RTSP) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.base.running {
		s.mu.Unlock()
		return ErrAlreadyStarted
	}
	s.mu.Unlock()

	// No relay registration needed. vision-taskd pulls directly from the camera.
	localURL := s.cfg.UpstreamURL

	s.mu.Lock()
	s.base.localURL = localURL
	s.base.markRunning(localURL)
	s.mu.Unlock()

	if s.cfg.OnStarted != nil {
		s.cfg.OnStarted(localURL)
	}

	l := logger.WithField("channel_id", s.cfg.ChannelID)
	l.Info().
		Str("upstream", s.cfg.UpstreamURL).
		Str("rtsp_url", localURL).
		Msg("RTSP source started (direct, no go2rtc relay)")
	return nil
}

// Stop marks the source as stopped. No relay cleanup needed.
func (s *RTSP) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.base.running {
		s.mu.Unlock()
		return ErrNotStarted
	}
	s.mu.Unlock()

	s.mu.Lock()
	s.base.markStopped()
	s.mu.Unlock()

	return nil
}
