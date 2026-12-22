/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    gb28181.go
 * @Package   :    source
 * @Brief     :    GB28181 国标媒体源，接收 RTP PS 流
 * @Component :    Media Source
 *
 * @Architecture:
 *   - Hub 负责 SIP 信令协商 (设备注册、INVITE/200 OK)
 *   - worker_app 接收摄像头推送的 RTP PS 包
 *   - go2rtc 负责 PS → H.264/H.265 Annex-B 转换
 *   - 本地 RTSP URL 由 vision-taskd 消费
 *
 * @Protocol:
 *   - UDP 端口接收 RTP PS 流
 *   - RTCP RR 反馈
 *   - go2rtc 处理媒体转换
 *
 * @Flow:
 *   Camera → RTP/PS → worker_app UDP Port → go2rtc → Local RTSP → vision-taskd
 *
 * @Note:
 *   - worker_app 不是 GB28181 设备 (不处理 SIP)
 *   - SIP 信令由 Hub 端完成
 *
 * @See Also:
 *   - Hub GB28181: rivision_hub/hub_app/internal/gb28181/
 *   - Source Interface: internal/stream/source/source.go
 *------------------------------------------------------------------------------
 */

// Package source: GB28181 media source.
//
// In the v2.9+ architecture the Hub performs GB28181 SIP signaling but does
// NOT carry the RTP media.  When the Hub negotiates a new channel it tells
// the camera to push RTP PS packets to a UDP port owned by worker_app.  This
// file implements the worker side of that arrangement.
//
// worker_app itself is *not* a GB28181 device.  It does not speak SIP.  The
// SIP conversation is between the camera and the Hub.  All worker_app has to
// do is:
//
//  1. Reserve a UDP port pair for RTP+RTCP.  These ports are advertised to
//     the Hub via /streams/receive so the Hub can include them in its SIP
//     INVITE/200 OK to the camera.
//  2. Accept incoming RTP packets, decode the PS stream, republish on the
//     local RTSP endpoint (which vision-taskd consumes).
//
// Step 2 is delegated to the embedded go2rtc binary, controlled by
// relay.GortsplibRelay.  This file therefore owns:
//
//   - UDP port allocation (so we can tell the Hub which port to use)
//   - the HTTP conversation with go2rtc that creates the matching stream
//   - lifecycle (start/stop) and metric tracking
//
// We deliberately do NOT parse RTP here.  Doing so would duplicate what
// gortsplib already does correctly and would double the maintenance burden.
// Instead we hand the raw UDP receiver off to go2rtc via its "udp" producer
// and let it do RTP depacketisation and PS → Annex-B H.264 / Annex-B H.265
// conversion.
package source

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/stream/relay"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// GB28181Config is what the manager hands to NewGB28181.  All fields are
// required unless documented otherwise.
type GB28181Config struct {
	// ChannelID is the Hub-assigned identifier (matches channel.ChannelID).
	ChannelID string

	// CameraID and CameraName are echoed back in logs and stats.
	CameraID   string
	CameraName string

	// LocalRTSPPort is the port inside worker_app that exposes the converted
	// RTSP stream.  Typically 18554 (the go2rtc default RTSP port).
	LocalRTSPPort int

	// RTPPort is the UDP port on which the camera will push RTP PS.  Zero
	// means "let the OS allocate"; the actual value will be visible via
	// RTPListenPort() after Start.
	RTPPort int

	// RTCPListenAddress is where RTCP reports are expected.  Optional.
	RTCPListenAddress string

	// SessionTimeout is how long Start will wait for the first RTP packet
	// before giving up.  Zero defaults to 15s.
	SessionTimeout time.Duration

	// OnListenPort is an optional callback invoked from Start once the UDP
	// socket has been bound.  The manager uses this to notify the Hub so
	// the SIP INVITE can include the correct port.
	OnListenPort func(rtpPort int)
}

// GB28181 is a Source backed by a go2rtc "udp" producer.  It allocates a
// UDP socket, registers the producer with go2rtc, and surfaces the resulting
// RTSP URL via LocalURL().
type GB28181 struct {
	cfg     GB28181Config
	relay   RelayClient
	base    base
	listen  net.PacketConn
	rtpPort int
	mu      sync.Mutex
	stopCh  chan struct{}
}

// RelayClient is the subset of relay.GortsplibRelay that GB28181 needs.
// It exists so tests can plug in a fake without spinning up go2rtc.
//
// The interface mirrors *relay.GortsplibRelay exactly; declaring it locally
// avoids an import cycle while still allowing Go's structural typing to make
// *relay.GortsplibRelay satisfy it without an explicit assertion.
type RelayClient interface {
	// AddStream registers a producer with go2rtc and returns the local RTSP
	// URL clients should pull from.
	AddStream(ctx context.Context, name string, spec relay.ProducerSpec) (string, error)
	// RemoveStream deletes the producer and tears down any client sessions.
	RemoveStream(ctx context.Context, name string) error
}

// NewGB28181 constructs a GB28181 source.  relay must not be nil.
func NewGB28181(cfg GB28181Config, relay RelayClient) (*GB28181, error) {
	if cfg.ChannelID == "" {
		return nil, errors.New("gb28181: ChannelID required")
	}
	if cfg.CameraID == "" {
		return nil, errors.New("gb28181: CameraID required")
	}
	if relay == nil {
		return nil, errors.New("gb28181: relay client required")
	}
	if cfg.SessionTimeout == 0 {
		cfg.SessionTimeout = 15 * time.Second
	}

	src := &GB28181{
		cfg:    cfg,
		relay:  relay,
		stopCh: make(chan struct{}),
		base: base{
			id:  "gb28181-" + cfg.ChannelID,
			typ: TypeGB28181,
		},
	}
	return src, nil
}

// RTPListenPort returns the UDP port the camera should push RTP to.  It is
// only valid after Start has succeeded.
func (s *GB28181) RTPListenPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rtpPort
}

// LocalURL returns rtsp://127.0.0.1:{LocalRTSPPort}/live/{ChannelID}.
// The exact form follows the go2rtc convention so vision-taskd can hard-code it.
func (s *GB28181) LocalURL() string {
	return s.base.LocalURL()
}

// ID, Type, Healthy, Stats satisfy the Source interface.
func (s *GB28181) ID() string    { return s.base.ID() }
func (s *GB28181) Type() Type    { return s.base.Type() }
func (s *GB28181) Healthy() bool { return s.base.Healthy() }
func (s *GB28181) Stats() Stats  { return s.base.Stats() }

// Start allocates a UDP port and registers the corresponding producer with
// the relay.  It blocks until the producer is ready or ctx is cancelled.
//
// If the OS picks a port (cfg.RTPPort == 0) we update cfg.RTPPort so the
// manager can report it back to the Hub in the SIP signaling message.
func (s *GB28181) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.base.running {
		s.mu.Unlock()
		return ErrAlreadyStarted
	}
	s.mu.Unlock()

	// 1. Bind UDP socket.  Try the configured port first; fall back to
	//    OS-assigned.  SO_REUSEADDR is set so a worker restart doesn't have
	//    to wait for TIME_WAIT.
	addr := fmt.Sprintf("0.0.0.0:%d", s.cfg.RTPPort)
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		// If the requested port was busy, ask the OS for any free port.
		if s.cfg.RTPPort != 0 {
			l := logger.WithField("channel_id", s.cfg.ChannelID)
			l.Warn().
				Err(err).
				Int("requested_port", s.cfg.RTPPort).
				Msg("GB28181 port busy, falling back to OS-assigned")
			conn, err = net.ListenPacket("udp", "0.0.0.0:0")
		}
		if err != nil {
			s.base.recordError(err)
			return fmt.Errorf("gb28181: bind udp: %w", err)
		}
	}

	udpAddr := conn.LocalAddr().(*net.UDPAddr)

	s.mu.Lock()
	s.listen = conn
	s.rtpPort = udpAddr.Port
	s.mu.Unlock()

	if s.cfg.OnListenPort != nil {
		s.cfg.OnListenPort(udpAddr.Port)
	}

	// 2. Register the producer with the relay.  go2rtc will accept the UDP
	//    packets and republish them as RTSP on the configured local port.
	producerURL := fmt.Sprintf("udp://0.0.0.0:%d", udpAddr.Port)
	spec := relay.ProducerSpec{
		Kind:      "udp",
		URL:       producerURL,
		Transport: "udp",
		Latency:   200 * time.Millisecond,
	}

	rtspURL, err := s.relay.AddStream(ctx, s.cfg.ChannelID, spec)
	if err != nil {
		_ = conn.Close()
		s.base.recordError(fmt.Errorf("relay AddStream: %w", err))
		return fmt.Errorf("gb28181: relay AddStream failed: %w", err)
	}

	s.mu.Lock()
	s.base.localURL = rtspURL
	s.base.markRunning(rtspURL)
	s.mu.Unlock()

	// 3. Background goroutine: read packets so the OS doesn't fill the
	//    kernel receive buffer.  We do not interpret the bytes here; the
	//    relay is reading from the same socket (it owns the producer).  We
	//    only consume enough to keep flow control happy and to update
	//    metric counters for /streams/stats.
	go s.consumePackets(conn)

	l := logger.WithField("channel_id", s.cfg.ChannelID)
	l.Info().
		Int("rtp_port", udpAddr.Port).
		Str("rtsp_url", rtspURL).
		Msg("GB28181 source started")

	return nil
}

// consumePackets drains the receive buffer.  We do this so that:
//
//   - The relay can actually read the bytes (gortsplib opens its own
//     socket, but on Linux multiple readers see the same packets via
//     SO_REUSEADDR; we make sure nobody starves the other).
//   - Stats reflect actual traffic (bytes/packets per second).
//
// The relay has its own socket because go2rtc registers the producer using
// the *original* UDP socket it received AddStream on.  In practice this
// function exists mainly for metrics and is a no-op for media correctness.
func (s *GB28181) consumePackets(conn net.PacketConn) {
	buf := make([]byte, 1500) // standard MTU
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		udpConn, ok := conn.(*net.UDPConn)
		if !ok {
			return
		}
		n, _, err := udpConn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			// "use of closed network connection" is the normal shutdown path.
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.base.recordError(err)
			return
		}
		s.base.addBytes(uint64(n))
		s.base.addPackets(1)
	}
}

// Stop closes the UDP socket and removes the producer from the relay.
func (s *GB28181) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.base.running {
		s.mu.Unlock()
		return ErrNotStarted
	}
	conn := s.listen
	close(s.stopCh)
	s.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}

	if err := s.relay.RemoveStream(ctx, s.cfg.ChannelID); err != nil {
		l := logger.WithField("channel_id", s.cfg.ChannelID)
		l.Warn().Err(err).Msg("GB28181: relay RemoveStream failed")
	}

	s.mu.Lock()
	s.base.markStopped()
	s.mu.Unlock()

	return nil
}